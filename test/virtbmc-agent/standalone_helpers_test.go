package virtbmcagent

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bmcv1 "kubevirt.io/kubevirtbmc/api/bmc/v1beta1"
	testutil "kubevirt.io/kubevirtbmc/test/util"
)

// Standalone e2e runs the same specs as the controller-managed suite, but the
// agent is a plain Deployment created by the test itself: no CRD, no
// controller, no cert-manager. Divergences from the managed mode:
//
//   - Agent config comes from flags/env (--standalone, --enable-ipmi,
//     --state-file, BMC_USERNAME/BMC_PASSWORD), so the "IPMI toggle" and
//     "storageClassName override" contexts — both CR-driven — are skipped.
//   - Boot override state lives in the state file, so assertions read it back
//     through the IPMI protocol (GetBootFlags is store-backed) instead of the
//     CR status.
//   - resetBootState clears the override through the Redfish protocol (PATCH
//     Boot.Enabled=Disabled) instead of writing the CR status directly.
//   - The state file lives on a PVC so the "survive agent pod restart" spec
//     exercises the file store's durability.

var standaloneMode = os.Getenv("AGENT_STANDALONE") == envTrueValue

const (
	standaloneUsername   = "admin"
	standalonePassword   = "password"
	standaloneSAName     = agentDeploymentName
	standaloneStatePVC   = agentDeploymentName + "-state"
	standaloneStateMount = "/var/lib/virtbmc"
)

var standalonePodLabels = map[string]string{
	bmcv1.VirtualMachineBMCNameLabel: agentBMCName,
	bmcv1.VMNameLabel:                agentVMName,
}

// ensureStandaloneAgent creates everything the standalone agent needs, in the
// same shape the controller would produce (Deployment/Service names, pod
// labels) so the shared specs and util helpers work unchanged.
func ensureStandaloneAgent(ctx context.Context, k8sClient client.Client, namespace string) error {
	objs := []client.Object{
		standaloneServiceAccount(namespace),
		standaloneRole(namespace),
		standaloneRoleBinding(namespace),
		standaloneStateVolumeClaim(namespace),
		standaloneDeployment(namespace),
		standaloneService(namespace),
	}
	for _, obj := range objs {
		if err := k8sClient.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	waitForAgentDeploymentReady(ctx, k8sClient, namespace, agentDeploymentName)
	return nil
}

func deleteStandaloneAgent(ctx context.Context, k8sClient client.Client, namespace string) {
	names := map[client.Object]string{
		&appsv1.Deployment{}:            agentDeploymentName,
		&corev1.Service{}:               agentDeploymentName,
		&corev1.ServiceAccount{}:        standaloneSAName,
		&rbacv1.Role{}:                  standaloneSAName,
		&rbacv1.RoleBinding{}:           standaloneSAName,
		&corev1.PersistentVolumeClaim{}: standaloneStatePVC,
	}
	for obj, name := range names {
		obj.SetName(name)
		obj.SetNamespace(namespace)
		if err := k8sClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	}
}

func standaloneServiceAccount(namespace string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: standaloneSAName, Namespace: namespace},
	}
}

// standaloneRole mirrors the RBAC documented for standalone mode: KubeVirt and
// CDI permissions only, nothing from bmc.kubevirt.io.
func standaloneRole(namespace string) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: standaloneSAName, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"kubevirt.io"},
				Resources: []string{"virtualmachines"},
				Verbs:     []string{"get", "watch", "update", "patch"},
			},
			{
				APIGroups: []string{"subresources.kubevirt.io"},
				Resources: []string{
					"virtualmachines/start", "virtualmachines/stop", "virtualmachines/restart",
					"virtualmachineinstances/pause", "virtualmachineinstances/unpause",
				},
				Verbs: []string{"update"},
			},
			{
				APIGroups: []string{"kubevirt.io"},
				Resources: []string{"virtualmachineinstances"},
				Verbs:     []string{"get", "watch"},
			},
			{
				APIGroups: []string{"cdi.kubevirt.io"},
				Resources: []string{"datavolumes"},
				Verbs:     []string{"create", "delete", "get"},
			},
		},
	}
}

func standaloneRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: standaloneSAName, Namespace: namespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     standaloneSAName,
		},
		Subjects: []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      standaloneSAName,
			Namespace: namespace,
		}},
	}
}

func standaloneStateVolumeClaim(namespace string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: standaloneStatePVC, Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Mi")},
			},
		},
	}
}

func standaloneDeployment(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agentDeploymentName,
			Namespace: namespace,
			Labels:    standalonePodLabels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			// Recreate avoids two pods fighting over the RWO state volume.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: standalonePodLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: standalonePodLabels},
				Spec: corev1.PodSpec{
					ServiceAccountName: standaloneSAName,
					Containers: []corev1.Container{{
						Name:  "virtbmc",
						Image: agentImage,
						Args: []string{
							"--address", "0.0.0.0",
							"--redfish-port", "10080",
							"--enable-ipmi", "--ipmi-port", "10623",
							"--standalone",
							"--state-file", standaloneStateMount + "/state.json",
							namespace, agentVMName,
						},
						Env: []corev1.EnvVar{
							{Name: "BMC_USERNAME", Value: standaloneUsername},
							{Name: "BMC_PASSWORD", Value: standalonePassword},
						},
						Ports: []corev1.ContainerPort{
							{Name: "redfish", ContainerPort: 10080, Protocol: corev1.ProtocolTCP},
							{Name: "ipmi", ContainerPort: 10623, Protocol: corev1.ProtocolUDP},
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/healthz",
									Port: intstr.FromString("redfish"),
								},
							},
							InitialDelaySeconds: 2,
							PeriodSeconds:       10,
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "state",
							MountPath: standaloneStateMount,
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: "state",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
								ClaimName: standaloneStatePVC,
							},
						},
					}},
				},
			},
		},
	}
}

func TestStandaloneDeploymentUsesHealthzProbe(t *testing.T) {
	probe := standaloneDeployment("default").Spec.Template.Spec.Containers[0].ReadinessProbe
	if probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Path != "/healthz" {
		t.Fatalf("standalone readiness probe must use the unauthenticated /healthz endpoint")
	}
}

func TestStandaloneRoleWatchesKubeVirtWithoutBMCPermissions(t *testing.T) {
	watched := map[string]bool{}
	for _, rule := range standaloneRole("default").Rules {
		for _, group := range rule.APIGroups {
			if group == bmcv1.GroupVersion.Group {
				t.Fatalf("standalone role must not require %s permissions", group)
			}
		}
		if !slices.Contains(rule.APIGroups, "kubevirt.io") || !slices.Contains(rule.Verbs, "watch") {
			continue
		}
		for _, resource := range rule.Resources {
			watched[resource] = true
		}
	}
	for _, resource := range []string{"virtualmachines", "virtualmachineinstances"} {
		if !watched[resource] {
			t.Errorf("standalone role must watch %s", resource)
		}
	}
	if !dataVolumeGet(standaloneRole("default").Rules) {
		t.Error("standaloneRole must grant get on datavolumes")
	}
}

// The bundled roles are what the agent ServiceAccount actually uses. A fake
// client never returns Forbidden, so this only checks the manifests grant get.
func TestBundledDataVolumeRolesAllowGet(t *testing.T) {
	for _, path := range []string{
		"../../config/standalone/standalone.yaml",
		"../../config/virtbmc/role.yaml",
	} {
		if !dataVolumeGet(clusterRoleRules(t, path)) {
			t.Errorf("%s must grant get on datavolumes", path)
		}
	}
}

func dataVolumeGet(rules []rbacv1.PolicyRule) bool {
	for _, rule := range rules {
		if slices.Contains(rule.APIGroups, "cdi.kubevirt.io") &&
			slices.Contains(rule.Resources, "datavolumes") &&
			slices.Contains(rule.Verbs, "get") {
			return true
		}
	}
	return false
}

func clusterRoleRules(t *testing.T, path string) []rbacv1.PolicyRule {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var role rbacv1.ClusterRole
		err := dec.Decode(&role)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if role.Kind == "ClusterRole" {
			return role.Rules
		}
	}
	t.Fatalf("%s has no ClusterRole", path)
	return nil
}

func standaloneService(namespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agentDeploymentName,
			Namespace: namespace,
			Labels:    standalonePodLabels,
		},
		Spec: corev1.ServiceSpec{
			Selector: standalonePodLabels,
			Ports: []corev1.ServicePort{
				{Name: "redfish", Port: 80, TargetPort: intstr.FromString("redfish"), Protocol: corev1.ProtocolTCP},
				{Name: "ipmi", Port: 623, TargetPort: intstr.FromString("ipmi"), Protocol: corev1.ProtocolUDP},
			},
		},
	}
}

func standaloneIPMIRequest(namespace string, args ...string) IPMIRequest {
	return IPMIRequest{
		ServiceHost: serviceHostname(agentVMName, namespace),
		Username:    standaloneUsername,
		Password:    standalonePassword,
		Args:        args,
	}
}

// verifyStandaloneBootOverride checks the recorded boot override through
// Redfish: GET /Systems/1 renders BootSourceOverrideEnabled from the agent's
// boot state, so the test never has to read the VM's bootOrder fields or the
// in-pod state file directly. Presence goes over Redfish here and the mode
// bit over IPMI in verifyStandaloneBootOverrideMode, so both protocol
// surfaces get covered.
func verifyStandaloneBootOverride(ctx context.Context, namespace string, shouldExist bool) {
	Eventually(func() bool {
		out, err := testutil.RunCurlRedfish(ctx, config, namespace, RedfishRequest{
			BaseURL:  redfishBaseURL(agentVMName, namespace),
			Method:   "GET",
			Path:     "/Systems/1",
			Username: standaloneUsername,
			Password: standalonePassword,
		})
		if err != nil {
			return false
		}
		disabled := strings.Contains(out, `"BootSourceOverrideEnabled":"Disabled"`)
		return disabled != shouldExist
	}, agentTestTimeout, agentTestInterval).Should(BeTrue(),
		"standalone boot override present should be %v (Redfish)", shouldExist)
}

// verifyStandaloneBootOverrideMode checks the persistence bit via ipmitool's
// rendering: "only next boot" (oneshot) vs "all future boots" (persistent).
func verifyStandaloneBootOverrideMode(ctx context.Context, namespace string, mode bmcv1.BootOverrideMode) {
	want := "only next boot"
	if mode == bmcv1.BootOverrideModePersistent {
		want = "all future boots"
	}
	Eventually(func() string {
		out, _, err := testutil.RunIPMIInCluster(ctx, config, namespace,
			standaloneIPMIRequest(namespace, "chassis", "bootparam", "get", "5"))
		if err != nil {
			return ""
		}
		if strings.Contains(out, want) {
			return want
		}
		return ""
	}, agentTestTimeout, agentTestInterval).Should(Equal(want),
		"standalone boot override mode should be %s", mode)
}

// clearStandaloneBootOverride clears the override through the Redfish protocol
// (PATCH Boot.BootSourceOverrideEnabled=Disabled with basic auth). It runs
// before the VM bootOrder cleanup in resetBootState: clearing after would let
// ClearBootOverrides restore the backed-up boot orders the cleanup just
// removed.
func clearStandaloneBootOverride(ctx context.Context, namespace string) {
	_, _ = testutil.RunCurlRedfish(ctx, config, namespace, RedfishRequest{
		BaseURL:  redfishBaseURL(agentVMName, namespace),
		Method:   "PATCH",
		Path:     "/Systems/1",
		Body:     `{"Boot":{"BootSourceOverrideEnabled":"Disabled"}}`,
		Username: standaloneUsername,
		Password: standalonePassword,
	})
}
