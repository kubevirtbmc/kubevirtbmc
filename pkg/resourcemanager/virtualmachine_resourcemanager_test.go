package resourcemanager

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdifake "kubevirt.io/client-go/containerizeddataimporter/fake"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
	kubevirttesting "kubevirt.io/client-go/testing"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bmcv1 "kubevirt.io/kubevirtbmc/api/bmc/v1beta1"
	"kubevirt.io/kubevirtbmc/pkg/accesslog"
	"kubevirt.io/kubevirtbmc/pkg/builder"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

const (
	testNamespace      = "test-namespace"
	testVMName         = "test-vm"
	testBMCName        = "test-bmc"
	testImageURL       = "http://127.0.0.1/test.iso"
	testImageSizeBytes = int64(1 << 30) // 1 GiB = 1073741824
)

type fakeVirtualMedia struct {
	called   bool
	imageURL string
	inserted bool
}

type failingStateStore struct {
	override *bmcv1.BootOverrideStatus
	saved    []*bmcv1.BootOverrideStatus
	getErr   error
	saveErr  error
}

func (s *failingStateStore) GetBootOverride(context.Context) (*bmcv1.BootOverrideStatus, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.override.DeepCopy(), nil
}

func (s *failingStateStore) SaveBootOverride(_ context.Context, override *bmcv1.BootOverrideStatus) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	s.override = override.DeepCopy()
	s.saved = append(s.saved, override.DeepCopy())
	return nil
}

func (s *failingStateStore) ClearBootOverride(context.Context) error {
	s.override = nil
	return nil
}

func newTestBMC() *bmcv1.VirtualMachineBMC {
	return &bmcv1.VirtualMachineBMC{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testBMCName},
	}
}

func withPrintableStatus(vm *kubevirtv1.VirtualMachine, status kubevirtv1.VirtualMachinePrintableStatus) *kubevirtv1.VirtualMachine {
	vm.Status.PrintableStatus = status
	return vm
}

// newTestBMCClient builds a typed fake client with the VirtualMachineBMC
// status subresource enabled, mirroring the real API server behavior.
func newTestBMCClient(objects ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = bmcv1.AddToScheme(scheme)
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&bmcv1.VirtualMachineBMC{}).
		WithObjects(objects...).
		Build()
}

func generateTestCAPEM(t *testing.T) []byte {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func (f *fakeVirtualMedia) Id() string {
	panic("implement me")
}

func (f *fakeVirtualMedia) OdataId() string {
	panic("implement me")
}

func (f *fakeVirtualMedia) Manage(OdataInterface) error {
	panic("implement me")
}

func (f *fakeVirtualMedia) ManagedBy(OdataInterface) error {
	panic("implement me")
}

func (f *fakeVirtualMedia) SetVirtualMedia(imageURL string, inserted bool) {
	f.called = true
	f.imageURL = imageURL
	f.inserted = inserted
}

func findPutSubresourceAction(actions []k8stesting.Action, subresource string) (k8stesting.Action, bool) {
	for _, action := range actions {
		if action.GetVerb() == "put" && action.GetSubresource() == subresource {
			return action, true
		}
	}

	return nil, false
}

func requirePutSubresourceAction(t *testing.T, actions []k8stesting.Action, subresource string) k8stesting.Action {
	t.Helper()

	action, ok := findPutSubresourceAction(actions, subresource)
	if ok {
		return action
	}

	require.Failf(t, "expected PUT subresource action", "subresource %q not found", subresource)
	return nil
}

func requirePutActionOptions[T any](t *testing.T, action k8stesting.Action, subresource string) *T {
	t.Helper()

	putAction, ok := action.(kubevirttesting.PutAction[*T])
	var expectedOptions *T
	require.Truef(
		t,
		ok,
		"expected PUT %q action to have options type %T, got action type %T",
		subresource,
		expectedOptions,
		action,
	)

	return putAction.GetOptions()
}

func TestVirtualMachineResourceManager_EjectMedia(t *testing.T) {
	testCases := []struct {
		name                 string
		virtualMedia         VirtualMediaInterface
		dv                   *cdiv1.DataVolume
		vm                   *kubevirtv1.VirtualMachine
		expectedVirtualMedia VirtualMediaInterface
		expectedDV           *cdiv1.DataVolume
		expectedVM           *kubevirtv1.VirtualMachine
		shouldError          bool
	}{
		{
			name:         "Eject media from a virtual machine who already has media inserted should success",
			virtualMedia: &fakeVirtualMedia{},
			dv: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(testImageURL).
				WithStorage(testImageSizeBytes).
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: "",
				inserted: false,
			},
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes().Build(),
			shouldError: false,
		},
		{
			name:         "Eject media from a virtual machine who already has media inserted and other volumes should success",
			virtualMedia: &fakeVirtualMedia{},
			dv: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(testImageURL).
				WithStorage(testImageSizeBytes).
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
					{
						Name: "cdrom",
						VolumeSource: kubevirtv1.VolumeSource{
							DataVolume: &kubevirtv1.DataVolumeSource{
								Name:         testVMName,
								Hotpluggable: true,
							},
						},
					},
				}...).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: "",
				inserted: false,
			},
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			shouldError: false,
		},
		{
			// Ejecting is idempotent: Ironic ejects before every insert, and a
			// drive that is already empty must not fail the deployment.
			name:         "Eject media from a virtual machine who doesn't have media inserted should succeed",
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: "",
				inserted: false,
			},
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			shouldError: false,
		},
		{
			// An eject that stopped after detaching the volume left the
			// DataVolume behind; the next eject removes it.
			name:         "Eject media from a virtual machine without media but with a leftover DataVolume should delete it",
			virtualMedia: &fakeVirtualMedia{},
			dv: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(testImageURL).
				WithStorage(testImageSizeBytes).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: "",
				inserted: false,
			},
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			shouldError: false,
		},
		{
			// Users often name a VM's own disk after the VM: a DataVolume that
			// does not look like virtual media is never deleted.
			name:         "Eject media from a virtual machine without media must not delete a non-media DataVolume named after it",
			virtualMedia: &fakeVirtualMedia{},
			dv: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(testImageURL).
				WithStorage(testImageSizeBytes).Build(),
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: "",
				inserted: false,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(testImageURL).
				WithStorage(testImageSizeBytes).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			shouldError: false,
		},
		{
			name:         "Eject media whose DataVolume is already gone should succeed",
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: "",
				inserted: false,
			},
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes().Build(),
			shouldError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeVirtClient := kubevirtfake.NewSimpleClientset(tc.vm)
			fakeCdiClient := cdifake.NewSimpleClientset()
			if tc.dv != nil {
				err := fakeCdiClient.Tracker().Add(tc.dv)
				require.NoError(t, err, "Mock resource should add into fake client tracker")
			}

			vmrm := &VirtualMachineResourceManager{
				virtClient:   fakeVirtClient,
				cdiClient:    fakeCdiClient,
				namespace:    testNamespace,
				name:         testVMName,
				virtualMedia: tc.virtualMedia,
			}

			err := vmrm.EjectMedia(context.Background())
			if tc.shouldError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			dv, err := fakeCdiClient.CdiV1beta1().DataVolumes(testNamespace).Get(context.TODO(), testVMName, metav1.GetOptions{})
			if tc.expectedDV == nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedDV, dv)
			}

			vm, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).Get(context.TODO(), testVMName, metav1.GetOptions{})
			if tc.expectedVM == nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedVM, vm)
			}

			if tc.expectedVirtualMedia != nil {
				require.Equal(t, tc.expectedVirtualMedia, vmrm.virtualMedia)
			}
		})
	}
}

// The virtual media state comes from the VM, so it is right after an
// interrupted insert or eject, an agent restart, or an edit by someone else.
func TestVirtualMachineResourceManager_GetVirtualMediaFollowsVM(t *testing.T) {
	testCases := []struct {
		name     string
		vm       *kubevirtv1.VirtualMachine
		dv       *cdiv1.DataVolume
		before   *fakeVirtualMedia
		expected *fakeVirtualMedia
	}{
		{
			name: "VM with a CD DataVolume reports it inserted, with its URL",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			dv:       builder.NewDataVolumeBuilder(testNamespace, testVMName).WithHTTPSource(testImageURL).WithStorage(testImageSizeBytes).Build(),
			before:   &fakeVirtualMedia{},
			expected: &fakeVirtualMedia{called: true, imageURL: testImageURL, inserted: true},
		},
		{
			name: "VM without a CD reports empty even if the agent thought otherwise",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes([]kubevirtv1.Volume{
					{
						Name: "default",
						VolumeSource: kubevirtv1.VolumeSource{
							PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{},
						},
					},
				}...).Build(),
			before:   &fakeVirtualMedia{imageURL: testImageURL, inserted: true},
			expected: &fakeVirtualMedia{called: true, imageURL: "", inserted: false},
		},
		{
			name: "VM with a CD whose DataVolume is gone still reports it inserted",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			before:   &fakeVirtualMedia{},
			expected: &fakeVirtualMedia{called: true, imageURL: "", inserted: true},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeCdiClient := cdifake.NewSimpleClientset()
			if tc.dv != nil {
				require.NoError(t, fakeCdiClient.Tracker().Add(tc.dv))
			}
			vmrm := &VirtualMachineResourceManager{
				virtClient:   kubevirtfake.NewSimpleClientset(tc.vm),
				cdiClient:    fakeCdiClient,
				namespace:    testNamespace,
				name:         testVMName,
				virtualMedia: tc.before,
			}
			vmedia, err := vmrm.GetVirtualMedia(context.Background())
			require.NoError(t, err)
			require.Equal(t, tc.expected, vmedia)
		})
	}
}

func TestVirtualMachineResourceManager_InsertMedia(t *testing.T) {
	// Mock HTTP server for GetRemoteFileSize
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(testImageSizeBytes, 10))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	imageURL := server.URL + "/test.iso"
	caPEM := generateTestCAPEM(t)

	testCases := []struct {
		name                 string
		imageURL             string
		storageClass         string
		volumeMode           *corev1.PersistentVolumeMode
		sizeMarginPercent    int
		insecureSkipVerify   bool
		caBundleConfigMap    string
		caBundleConfigMapObj *corev1.ConfigMap
		virtualMedia         VirtualMediaInterface
		dv                   *cdiv1.DataVolume
		vm                   *kubevirtv1.VirtualMachine
		expectedVirtualMedia VirtualMediaInterface
		expectedDV           *cdiv1.DataVolume
		expectedVM           *kubevirtv1.VirtualMachine
		shouldError          bool
	}{
		{
			name:         "Insert media into a virtual machine who has no media inserted should success",
			imageURL:     imageURL,
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			name:         "Insert media with --storage-class set should use that StorageClass",
			imageURL:     imageURL,
			storageClass: "custom-storage-class",
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).
				WithStorageClass("custom-storage-class").
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			name:         "Insert media with --volume-mode block set should use that VolumeMode",
			imageURL:     imageURL,
			volumeMode:   util.Ptr(corev1.PersistentVolumeBlock),
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).
				WithAccessModes(corev1.ReadWriteOnce).
				WithVolumeMode(corev1.PersistentVolumeBlock).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			name:               "Insert media with --virtual-media-insecure-skip-verify set should mark the DataVolume insecure",
			imageURL:           imageURL,
			insecureSkipVerify: true,
			virtualMedia:       &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).
				WithInsecureSkipVerify(true).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			name:              "Insert media with --virtual-media-ca-bundle-configmap set should reference the ConfigMap on the DataVolume",
			imageURL:          imageURL,
			caBundleConfigMap: "custom-ca",
			caBundleConfigMapObj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "custom-ca"},
				Data:       map[string]string{util.CABundleConfigMapKey: string(caPEM)},
			},
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).
				WithCertConfigMap("custom-ca").
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			name:              "Insert media with --virtual-media-ca-bundle-configmap pointing to a missing ConfigMap should fail",
			imageURL:          imageURL,
			caBundleConfigMap: "missing-ca",
			virtualMedia:      &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			shouldError: true,
		},
		{
			name:              "Insert media with --datavolume-size-margin set should pad the requested size",
			imageURL:          imageURL,
			sizeMarginPercent: 30,
			virtualMedia:      &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(util.WithImportMargin(testImageSizeBytes, 30)).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			name:     "Insert media into a virtual machine who has uninitialized virtual media should fail",
			imageURL: imageURL,
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().Build(),
			shouldError: true,
		},
		{
			name:         "Insert media into a virtual machine who has empty template should fail",
			imageURL:     imageURL,
			virtualMedia: &fakeVirtualMedia{},
			vm:           builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
			expectedVM:   builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
			shouldError:  true,
		},
		{
			name:         "Insert media into a virtual machine who has no CD-ROM disks should fail",
			imageURL:     imageURL,
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithDisk("default", nil).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithDisk("default", nil).Build(),
			shouldError: true,
		},
		{
			name:         "Insert media into a virtual machine who has multiple CD-ROM disks should success",
			imageURL:     imageURL,
			virtualMedia: &fakeVirtualMedia{},
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithCDRomDisk("cdrom-2", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithCDRomDisk("cdrom-2", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			// A DataVolume named after the VM that the VM does not use (left by
			// an interrupted eject) must not block the insert.
			name:         "Insert media into a virtual machine with a leftover DataVolume should replace it",
			imageURL:     imageURL,
			virtualMedia: &fakeVirtualMedia{},
			dv: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource("http://127.0.0.1/old.iso").
				WithStorage(testImageSizeBytes).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).Build(),
			expectedVirtualMedia: &fakeVirtualMedia{
				called:   true,
				imageURL: imageURL,
				inserted: true,
			},
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).
				WithAnnotation("cdi.kubevirt.io/storage.bind.immediate.requested", "").
				WithLabel(util.LabelVirtualMedia, testVMName).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: false,
		},
		{
			name:         "Insert media into a virtual machine who already has media inserted should fail",
			imageURL:     imageURL,
			virtualMedia: &fakeVirtualMedia{},
			dv: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).Build(),
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			expectedDV: builder.NewDataVolumeBuilder(testNamespace, testVMName).
				WithHTTPSource(imageURL).
				WithStorage(testImageSizeBytes).Build(),
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithTemplate().
				WithCDRomDisk("cdrom", nil).
				WithVolumes(kubevirtv1.Volume{
					Name: "cdrom",
					VolumeSource: kubevirtv1.VolumeSource{
						DataVolume: &kubevirtv1.DataVolumeSource{
							Name:         testVMName,
							Hotpluggable: true,
						},
					},
				}).Build(),
			shouldError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeVirtClient := kubevirtfake.NewSimpleClientset(tc.vm)
			fakeCdiClient := cdifake.NewSimpleClientset()
			if tc.dv != nil {
				err := fakeCdiClient.Tracker().Add(tc.dv)
				require.NoError(t, err, "Mock resource should add into fake client tracker")
			}

			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				cdiClient:  fakeCdiClient,
				namespace:  testNamespace,
				name:       testVMName,
				vmConfigSource: NewStaticVirtualMediaConfigSource(VirtualMediaConfig{
					StorageClass:       tc.storageClass,
					VolumeMode:         tc.volumeMode,
					SizeMarginPercent:  tc.sizeMarginPercent,
					InsecureSkipVerify: tc.insecureSkipVerify,
					CABundleConfigMap:  tc.caBundleConfigMap,
				}),
				virtualMedia: tc.virtualMedia,
			}

			if tc.caBundleConfigMap != "" {
				var objs []client.Object
				if tc.caBundleConfigMapObj != nil {
					objs = append(objs, tc.caBundleConfigMapObj)
				}
				vmrm.kubeClient = newTestBMCClient(objs...)
			}

			err := vmrm.InsertMedia(context.Background(), tc.imageURL)
			if tc.shouldError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			dv, err := fakeCdiClient.CdiV1beta1().DataVolumes(testNamespace).Get(context.TODO(), testVMName, metav1.GetOptions{})
			if tc.expectedDV == nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedDV, dv)
			}

			vm, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).Get(context.TODO(), testVMName, metav1.GetOptions{})
			if tc.expectedVM == nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedVM, vm)
			}

			if tc.expectedVirtualMedia != nil {
				require.Equal(t, tc.expectedVirtualMedia, vmrm.virtualMedia)
			}
		})
	}
}

func TestVirtualMachineResourceManager_GetComputerSystemPowerState(t *testing.T) {
	testCases := []struct {
		name          string
		printable     kubevirtv1.VirtualMachinePrintableStatus
		ready         bool
		runStrategy   kubevirtv1.VirtualMachineRunStrategy
		stateChanges  []kubevirtv1.VirtualMachineStateChangeRequest
		hasVMI        bool
		vmiPhase      kubevirtv1.VirtualMachineInstancePhase
		vmiConditions []kubevirtv1.VirtualMachineInstanceCondition
		deleting      bool
		expected      server.ResourcePowerState
	}{
		{name: "running VM", printable: kubevirtv1.VirtualMachineStatusRunning, expected: server.RESOURCEPOWERSTATE_ON},
		{name: "migrating VM remains on", printable: kubevirtv1.VirtualMachineStatusMigrating, expected: server.RESOURCEPOWERSTATE_ON},
		{name: "stopped VM overrides stale ready status", printable: kubevirtv1.VirtualMachineStatusStopped, ready: true, expected: server.RESOURCEPOWERSTATE_OFF},
		{
			name:      "stopped Always VM with succeeded VMI is on between restarts (#342)",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name:      "stopped Always VM with failed VMI is on between restarts",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			hasVMI: true, vmiPhase: kubevirtv1.Failed, expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name:      "stopped Always VM without VMI is on",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name:      "stopped Always VM with scheduling VMI is on",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			hasVMI: true, vmiPhase: kubevirtv1.Scheduling, expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name:      "stopped Always VM being deleted with succeeded VMI is off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			deleting: true, hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name:      "stopped Halted VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyHalted,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name:      "stopped RerunOnFailure VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyRerunOnFailure,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name:      "stopped RerunOnFailure VM without VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyRerunOnFailure,
			expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name:      "stopped RerunOnFailure VM with failed VMI is on between restarts",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyRerunOnFailure,
			hasVMI: true, vmiPhase: kubevirtv1.Failed, expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name:      "stopped Manual VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyManual,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name:      "stopped Once VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyOnce,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{name: "paused VM", printable: kubevirtv1.VirtualMachineStatusPaused, expected: server.RESOURCEPOWERSTATE_PAUSED},
		{name: "starting VM", printable: kubevirtv1.VirtualMachineStatusStarting, expected: server.RESOURCEPOWERSTATE_POWERING_ON},
		{name: "provisioning VM with start intent", printable: kubevirtv1.VirtualMachineStatusProvisioning, runStrategy: kubevirtv1.RunStrategyAlways, expected: server.RESOURCEPOWERSTATE_POWERING_ON},
		{name: "provisioning halted VM is off", printable: kubevirtv1.VirtualMachineStatusProvisioning, runStrategy: kubevirtv1.RunStrategyHalted, expected: server.RESOURCEPOWERSTATE_OFF},
		{
			name: "provisioning VM with pending start request", printable: kubevirtv1.VirtualMachineStatusProvisioning,
			runStrategy: kubevirtv1.RunStrategyHalted,
			stateChanges: []kubevirtv1.VirtualMachineStateChangeRequest{{
				Action: kubevirtv1.StartRequest,
			}},
			expected: server.RESOURCEPOWERSTATE_POWERING_ON,
		},
		{name: "VM waiting for volume binding", printable: kubevirtv1.VirtualMachineStatusWaitingForVolumeBinding, expected: server.RESOURCEPOWERSTATE_POWERING_ON},
		{
			name: "provisioning Once VM before first automatic start", printable: kubevirtv1.VirtualMachineStatusProvisioning,
			runStrategy: kubevirtv1.RunStrategyOnce, expected: server.RESOURCEPOWERSTATE_POWERING_ON,
		},
		{
			name: "provisioning Once VM with non-final VMI", printable: kubevirtv1.VirtualMachineStatusProvisioning,
			runStrategy: kubevirtv1.RunStrategyOnce, hasVMI: true, vmiPhase: kubevirtv1.Scheduling,
			expected: server.RESOURCEPOWERSTATE_POWERING_ON,
		},
		{
			name: "provisioning Once VM with completed VMI", printable: kubevirtv1.VirtualMachineStatusProvisioning,
			runStrategy: kubevirtv1.RunStrategyOnce, hasVMI: true, vmiPhase: kubevirtv1.Succeeded,
			expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name: "provisioning Manual VM before first start", printable: kubevirtv1.VirtualMachineStatusProvisioning,
			runStrategy: kubevirtv1.RunStrategyManual, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name: "provisioning Manual VM with non-final VMI", printable: kubevirtv1.VirtualMachineStatusProvisioning,
			runStrategy: kubevirtv1.RunStrategyManual, hasVMI: true, vmiPhase: kubevirtv1.Scheduling,
			expected: server.RESOURCEPOWERSTATE_POWERING_ON,
		},
		{
			name: "provisioning Manual VM with completed VMI", printable: kubevirtv1.VirtualMachineStatusProvisioning,
			runStrategy: kubevirtv1.RunStrategyManual, hasVMI: true, vmiPhase: kubevirtv1.Succeeded,
			expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{name: "stopping VM", printable: kubevirtv1.VirtualMachineStatusStopping, expected: server.RESOURCEPOWERSTATE_POWERING_OFF},
		{name: "terminating VM", printable: kubevirtv1.VirtualMachineStatusTerminating, expected: server.RESOURCEPOWERSTATE_POWERING_OFF},
		{
			name: "unknown VM falls back to running VMI", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Running, expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name: "empty VM status falls back to VMI", printable: "",
			hasVMI: true, vmiPhase: kubevirtv1.Running, expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name: "crash loop falls back to pending VMI", printable: kubevirtv1.VirtualMachineStatusCrashLoopBackOff,
			hasVMI: true, vmiPhase: kubevirtv1.Pending, expected: server.RESOURCEPOWERSTATE_POWERING_ON,
		},
		{
			name:      "crash loop Always VM without VMI is on until the backoff retry",
			printable: kubevirtv1.VirtualMachineStatusCrashLoopBackOff, runStrategy: kubevirtv1.RunStrategyAlways,
			expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name:      "crash loop Always VM with failed VMI is on until the backoff retry",
			printable: kubevirtv1.VirtualMachineStatusCrashLoopBackOff, runStrategy: kubevirtv1.RunStrategyAlways,
			hasVMI: true, vmiPhase: kubevirtv1.Failed, expected: server.RESOURCEPOWERSTATE_ON,
		},
		{
			name: "image pull error falls back to scheduling VMI", printable: kubevirtv1.VirtualMachineStatusErrImagePull,
			hasVMI: true, vmiPhase: kubevirtv1.Scheduling, expected: server.RESOURCEPOWERSTATE_POWERING_ON,
		},
		{
			name: "unschedulable VM falls back to scheduled VMI", printable: kubevirtv1.VirtualMachineStatusUnschedulable,
			hasVMI: true, vmiPhase: kubevirtv1.Scheduled, expected: server.RESOURCEPOWERSTATE_POWERING_ON,
		},
		{
			name: "unknown VM with paused VMI", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Running,
			vmiConditions: []kubevirtv1.VirtualMachineInstanceCondition{{
				Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue,
			}},
			expected: server.RESOURCEPOWERSTATE_PAUSED,
		},
		{
			name: "unknown VM with succeeded VMI", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name: "unknown VM with failed VMI", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Failed, expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name: "unknown VM without VMI is off", printable: kubevirtv1.VirtualMachineStatusUnknown,
			expected: server.RESOURCEPOWERSTATE_OFF,
		},
		{
			name: "unknown VMI phase omits power state", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Unknown, expected: "",
		},
		{
			name: "unset VMI phase omits power state", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: "", expected: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build()
			vm.Status.PrintableStatus = tc.printable
			vm.Status.Ready = tc.ready
			if tc.runStrategy != "" {
				vm.Spec.RunStrategy = &tc.runStrategy
			}
			if tc.deleting {
				now := metav1.Now()
				vm.DeletionTimestamp = &now
			}
			vm.Status.StateChangeRequests = tc.stateChanges
			objects := []runtime.Object{vm}
			if tc.hasVMI {
				objects = append(objects, &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase:      tc.vmiPhase,
						Conditions: tc.vmiConditions,
					},
				})
			}
			fakeVirtClient := kubevirtfake.NewSimpleClientset(objects...)
			vmrm := &VirtualMachineResourceManager{
				virtClient:     fakeVirtClient,
				namespace:      testNamespace,
				name:           testVMName,
				computerSystem: NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF),
			}

			got, err := vmrm.GetComputerSystem(context.Background())
			require.NoError(t, err)
			require.Equal(t, tc.expected, got.GetPowerState())
			if tc.expected != "" {
				require.True(t, tc.expected.IsValid())
			}

			vmiReads := 0
			for _, action := range fakeVirtClient.Actions() {
				if action.GetVerb() == "get" && action.GetResource().Resource == "virtualmachineinstances" {
					vmiReads++
				}
			}
			require.Equal(t, 1, vmiReads)

			if tc.expected == "" {
				adapter, ok := got.(*ComputerSystemAdapter)
				require.True(t, ok)
				data, err := json.Marshal(adapter.ComputerSystem())
				require.NoError(t, err)
				var body map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(data, &body))
				require.NotContains(t, body, "PowerState")
			}
		})
	}
}

func TestVirtualMachineResourceManager_GetComputerSystemPowerStateVMIError(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build()
	vm.Status.PrintableStatus = kubevirtv1.VirtualMachineStatusUnknown
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)
	injectGetError(t, fakeVirtClient, "virtualmachineinstances")
	vmrm := &VirtualMachineResourceManager{
		virtClient:     fakeVirtClient,
		namespace:      testNamespace,
		name:           testVMName,
		computerSystem: NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF),
	}

	_, err := vmrm.GetComputerSystem(context.Background())
	require.ErrorContains(t, err, "verify get failed")
}

func TestVirtualMachineResourceManager_GetComputerSystemFollowsVMHardware(t *testing.T) {
	ctx := context.Background()
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain: kubevirtv1.DomainSpec{
						CPU: &kubevirtv1.CPU{
							Sockets: 2,
							Cores:   3,
							Threads: 2,
							Model:   "host-passthrough",
						},
						Memory: &kubevirtv1.Memory{Guest: util.Ptr(k8sresource.MustParse("1536Mi"))},
					},
				},
			},
		},
	}
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)
	vmrm := &VirtualMachineResourceManager{
		virtClient:     fakeVirtClient,
		namespace:      testNamespace,
		name:           testVMName,
		computerSystem: NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF),
	}

	getSystem := func() *ComputerSystemAdapter {
		t.Helper()
		got, err := vmrm.GetComputerSystem(ctx)
		require.NoError(t, err)
		adapter, ok := got.(*ComputerSystemAdapter)
		require.True(t, ok)
		return adapter
	}

	cs := getSystem().ComputerSystem()
	require.Equal(t, util.Ptr(int64(2)), cs.ProcessorSummary.Count)
	require.Equal(t, util.Ptr(int64(6)), cs.ProcessorSummary.CoreCount)
	require.Equal(t, util.Ptr(int64(12)), cs.ProcessorSummary.LogicalProcessorCount)
	require.True(t, cs.ProcessorSummary.ThreadingEnabled)
	require.Equal(t, util.Ptr("host-passthrough"), cs.ProcessorSummary.Model)
	require.Equal(t, util.Ptr(float32(1.5)), cs.MemorySummary.TotalSystemMemoryGiB)
	first := cs

	vm.Spec.Template.Spec.Domain.CPU = &kubevirtv1.CPU{Sockets: 4}
	vm.Spec.Template.Spec.Domain.Memory.Guest = util.Ptr(k8sresource.MustParse("512Mi"))
	updated, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Update(ctx, vm, metav1.UpdateOptions{})
	require.NoError(t, err)
	vm = updated

	cs = getSystem().ComputerSystem()
	require.Equal(t, util.Ptr(int64(4)), cs.ProcessorSummary.Count)
	require.Equal(t, util.Ptr(int64(4)), cs.ProcessorSummary.CoreCount)
	require.Equal(t, util.Ptr(int64(4)), cs.ProcessorSummary.LogicalProcessorCount)
	require.False(t, cs.ProcessorSummary.ThreadingEnabled)
	require.Nil(t, cs.ProcessorSummary.Model)
	require.Equal(t, util.Ptr(float32(0.5)), cs.MemorySummary.TotalSystemMemoryGiB)
	require.NotSame(t, first, cs)
	require.Equal(t, util.Ptr(int64(2)), first.ProcessorSummary.Count)
	require.Equal(t, util.Ptr(int64(6)), first.ProcessorSummary.CoreCount)
	require.Equal(t, util.Ptr(int64(12)), first.ProcessorSummary.LogicalProcessorCount)
	require.Equal(t, util.Ptr(float32(1.5)), first.MemorySummary.TotalSystemMemoryGiB)

	vm.Spec.Template = nil
	_, err = fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Update(ctx, vm, metav1.UpdateOptions{})
	require.NoError(t, err)

	cs = getSystem().ComputerSystem()
	require.Nil(t, cs.ProcessorSummary.Count)
	require.Nil(t, cs.ProcessorSummary.CoreCount)
	require.Nil(t, cs.ProcessorSummary.LogicalProcessorCount)
	require.Nil(t, cs.MemorySummary.TotalSystemMemoryGiB)
}

func TestVirtualMachineResourceManager_GetComputerSystemUsesRuntimeHardware(t *testing.T) {
	newVMI := func(topology *kubevirtv1.CPUTopology, guestCurrent *k8sresource.Quantity) *kubevirtv1.VirtualMachineInstance {
		return &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
			Spec: kubevirtv1.VirtualMachineInstanceSpec{
				Domain: kubevirtv1.DomainSpec{
					CPU:    &kubevirtv1.CPU{Sockets: 2, Cores: 3, Threads: 2, Model: "vmi-model"},
					Memory: &kubevirtv1.Memory{Guest: util.Ptr(k8sresource.MustParse("2Gi"))},
				},
			},
			Status: kubevirtv1.VirtualMachineInstanceStatus{
				CurrentCPUTopology: topology,
				Memory:             &kubevirtv1.MemoryStatus{GuestCurrent: guestCurrent},
			},
		}
	}

	testCases := []struct {
		name              string
		vmi               *kubevirtv1.VirtualMachineInstance
		expectedCount     int64
		expectedCores     int64
		expectedLogical   int64
		expectedMemoryGiB float32
		expectedThreading bool
		expectedModel     *string
	}{
		{
			name: "runtime status overrides VMI spec",
			vmi: newVMI(
				&kubevirtv1.CPUTopology{Sockets: 4, Cores: 2, Threads: 2},
				util.Ptr(k8sresource.MustParse("6Gi")),
			),
			expectedCount: 4, expectedCores: 8, expectedLogical: 16,
			expectedMemoryGiB: 6, expectedThreading: true, expectedModel: util.Ptr("vmi-model"),
		},
		{
			name:          "VMI spec is the fallback when runtime status is missing",
			vmi:           newVMI(nil, nil),
			expectedCount: 2, expectedCores: 6, expectedLogical: 12,
			expectedMemoryGiB: 2, expectedThreading: true, expectedModel: util.Ptr("vmi-model"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
				Spec: kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
					Spec: kubevirtv1.VirtualMachineInstanceSpec{Domain: kubevirtv1.DomainSpec{
						CPU:    &kubevirtv1.CPU{Sockets: 1},
						Memory: &kubevirtv1.Memory{Guest: util.Ptr(k8sresource.MustParse("1Gi"))},
					}},
				}},
			}
			vmrm := &VirtualMachineResourceManager{
				virtClient:     kubevirtfake.NewSimpleClientset(vm, tc.vmi),
				namespace:      testNamespace,
				name:           testVMName,
				computerSystem: NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF),
			}
			got, err := vmrm.GetComputerSystem(context.Background())
			require.NoError(t, err)
			cs := got.(*ComputerSystemAdapter).ComputerSystem()
			require.Equal(t, util.Ptr(tc.expectedCount), cs.ProcessorSummary.Count)
			require.Equal(t, util.Ptr(tc.expectedCores), cs.ProcessorSummary.CoreCount)
			require.Equal(t, util.Ptr(tc.expectedLogical), cs.ProcessorSummary.LogicalProcessorCount)
			require.Equal(t, tc.expectedThreading, cs.ProcessorSummary.ThreadingEnabled)
			require.Equal(t, tc.expectedModel, cs.ProcessorSummary.Model)
			require.Equal(t, util.Ptr(tc.expectedMemoryGiB), cs.MemorySummary.TotalSystemMemoryGiB)
		})
	}
}

func TestVirtualMachineResourceManager_GetComputerSystemIgnoresFinalVMIHardware(t *testing.T) {
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
		Spec: kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
			Spec: kubevirtv1.VirtualMachineInstanceSpec{Domain: kubevirtv1.DomainSpec{
				CPU:    &kubevirtv1.CPU{Sockets: 1},
				Memory: &kubevirtv1.Memory{Guest: util.Ptr(k8sresource.MustParse("1Gi"))},
			}},
		}},
	}
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
		Spec: kubevirtv1.VirtualMachineInstanceSpec{Domain: kubevirtv1.DomainSpec{
			CPU:    &kubevirtv1.CPU{Sockets: 8},
			Memory: &kubevirtv1.Memory{Guest: util.Ptr(k8sresource.MustParse("8Gi"))},
		}},
		Status: kubevirtv1.VirtualMachineInstanceStatus{Phase: kubevirtv1.Succeeded},
	}
	vmrm := &VirtualMachineResourceManager{
		virtClient:     kubevirtfake.NewSimpleClientset(vm, vmi),
		namespace:      testNamespace,
		name:           testVMName,
		computerSystem: NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF),
	}

	got, err := vmrm.GetComputerSystem(context.Background())
	require.NoError(t, err)
	cs := got.(*ComputerSystemAdapter).ComputerSystem()
	require.Equal(t, util.Ptr(int64(1)), cs.ProcessorSummary.Count)
	require.Equal(t, util.Ptr(int64(1)), cs.ProcessorSummary.CoreCount)
	require.Equal(t, util.Ptr(int64(1)), cs.ProcessorSummary.LogicalProcessorCount)
	require.Equal(t, util.Ptr(float32(1)), cs.MemorySummary.TotalSystemMemoryGiB)
}

func TestVirtualMachineResourceManager_GetComputerSystemOmitsHardwareForStoppedInstancetypeVM(t *testing.T) {
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
		Spec: kubevirtv1.VirtualMachineSpec{
			Instancetype: &kubevirtv1.InstancetypeMatcher{Name: "test-instancetype"},
			Template:     &kubevirtv1.VirtualMachineInstanceTemplateSpec{},
		},
		Status: kubevirtv1.VirtualMachineStatus{PrintableStatus: kubevirtv1.VirtualMachineStatusStopped},
	}
	vmrm := &VirtualMachineResourceManager{
		virtClient:     kubevirtfake.NewSimpleClientset(vm),
		namespace:      testNamespace,
		name:           testVMName,
		computerSystem: NewComputerSystem("1", "test", "", "", server.RESOURCEPOWERSTATE_OFF),
	}

	got, err := vmrm.GetComputerSystem(context.Background())
	require.NoError(t, err)
	cs := got.(*ComputerSystemAdapter).ComputerSystem()
	require.Nil(t, cs.ProcessorSummary.Count)
	require.Nil(t, cs.ProcessorSummary.CoreCount)
	require.Nil(t, cs.ProcessorSummary.LogicalProcessorCount)
	require.Nil(t, cs.MemorySummary.TotalSystemMemoryGiB)
}

func TestVirtualMachineResourceManager_GetPowerStatus(t *testing.T) {
	testCases := []struct {
		name          string
		printable     kubevirtv1.VirtualMachinePrintableStatus
		ready         bool
		runStrategy   kubevirtv1.VirtualMachineRunStrategy
		stateChanges  []kubevirtv1.VirtualMachineStateChangeRequest
		hasVMI        bool
		vmiPhase      kubevirtv1.VirtualMachineInstancePhase
		vmiConditions []kubevirtv1.VirtualMachineInstanceCondition
		deleting      bool
		expect        bool
		shouldError   bool
	}{
		{name: "running VM is on without requiring readiness", printable: kubevirtv1.VirtualMachineStatusRunning, expect: true},
		{name: "paused VM remains on", printable: kubevirtv1.VirtualMachineStatusPaused, expect: true},
		{name: "migrating VM remains on", printable: kubevirtv1.VirtualMachineStatusMigrating, expect: true},
		{name: "stopped VM overrides stale ready", printable: kubevirtv1.VirtualMachineStatusStopped, ready: true, expect: false},
		{
			name:      "stopped Always VM with succeeded VMI is on between restarts (#342)",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expect: true,
		},
		{
			name:      "stopped Always VM with failed VMI is on between restarts",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			hasVMI: true, vmiPhase: kubevirtv1.Failed, expect: true,
		},
		{
			name:      "stopped Always VM without VMI is on",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			expect: true,
		},
		{
			name:      "stopped Always VM being deleted with succeeded VMI is off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyAlways,
			deleting: true, hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expect: false,
		},
		{
			name:      "stopped Halted VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyHalted,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expect: false,
		},
		{
			name:      "stopped RerunOnFailure VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyRerunOnFailure,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expect: false,
		},
		{
			name:      "stopped RerunOnFailure VM with failed VMI is on between restarts",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyRerunOnFailure,
			hasVMI: true, vmiPhase: kubevirtv1.Failed, expect: true,
		},
		{
			name:      "stopped Manual VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyManual,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expect: false,
		},
		{
			name:      "stopped Once VM with succeeded VMI stays off",
			printable: kubevirtv1.VirtualMachineStatusStopped, runStrategy: kubevirtv1.RunStrategyOnce,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expect: false,
		},
		{
			name: "starting VM with running VMI is already on", printable: kubevirtv1.VirtualMachineStatusStarting,
			hasVMI: true, vmiPhase: kubevirtv1.Running, expect: true,
		},
		{
			name: "starting VM with scheduling VMI is off", printable: kubevirtv1.VirtualMachineStatusStarting,
			hasVMI: true, vmiPhase: kubevirtv1.Scheduling, expect: false,
		},
		{
			name: "starting Always VM with scheduling VMI stays on", printable: kubevirtv1.VirtualMachineStatusStarting,
			runStrategy: kubevirtv1.RunStrategyAlways, hasVMI: true, vmiPhase: kubevirtv1.Scheduling, expect: true,
		},
		{
			name:      "crash loop Always VM without VMI stays on",
			printable: kubevirtv1.VirtualMachineStatusCrashLoopBackOff, runStrategy: kubevirtv1.RunStrategyAlways,
			expect: true,
		},
		{
			name: "unschedulable Always VM with scheduling VMI stays on", printable: kubevirtv1.VirtualMachineStatusUnschedulable,
			runStrategy: kubevirtv1.RunStrategyAlways, hasVMI: true, vmiPhase: kubevirtv1.Scheduling, expect: true,
		},
		{
			name: "stopping VM with running VMI remains on", printable: kubevirtv1.VirtualMachineStatusStopping,
			hasVMI: true, vmiPhase: kubevirtv1.Running, expect: true,
		},
		{name: "terminating VM without VMI is off", printable: kubevirtv1.VirtualMachineStatusTerminating, expect: false},
		{name: "waiting for volume binding without VMI is off", printable: kubevirtv1.VirtualMachineStatusWaitingForVolumeBinding, expect: false},
		{
			name: "unknown VM with running VMI is on", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Running, expect: true,
		},
		{
			name: "unknown VM with paused VMI is on", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Running,
			vmiConditions: []kubevirtv1.VirtualMachineInstanceCondition{{
				Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue,
			}},
			expect: true,
		},
		{
			name: "unknown VM with pending VMI is off", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Pending, expect: false,
		},
		{
			name: "unknown VM with succeeded VMI is off", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Succeeded, expect: false,
		},
		{
			name: "unknown VM with failed VMI is off", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Failed, expect: false,
		},
		{name: "unknown VM without VMI is off", printable: kubevirtv1.VirtualMachineStatusUnknown, expect: false},
		{
			name: "empty status ignores stale ready without VMI", printable: "", ready: true, expect: false,
		},
		{
			name: "unset VMI phase is off", printable: "",
			hasVMI: true, vmiPhase: kubevirtv1.VmPhaseUnset, expect: false,
		},
		{
			name: "waiting for sync VMI is off", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.WaitingForSync, expect: false,
		},
		{
			name: "unknown VMI phase returns an error", printable: kubevirtv1.VirtualMachineStatusUnknown,
			hasVMI: true, vmiPhase: kubevirtv1.Unknown, shouldError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(tc.ready).Build()
			vm.Status.PrintableStatus = tc.printable
			if tc.runStrategy != "" {
				vm.Spec.RunStrategy = &tc.runStrategy
			}
			if tc.deleting {
				now := metav1.Now()
				vm.DeletionTimestamp = &now
			}
			objects := []runtime.Object{vm}
			if tc.hasVMI {
				objects = append(objects, &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase:      tc.vmiPhase,
						Conditions: tc.vmiConditions,
					},
				})
			}
			fakeVirtClient := kubevirtfake.NewSimpleClientset(objects...)
			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				namespace:  testNamespace,
				name:       testVMName,
			}

			status, err := vmrm.GetPowerStatus(context.Background())
			if tc.shouldError {
				require.Error(t, err)
				require.False(t, status)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expect, status)
		})
	}
}

func TestVirtualMachineResourceManager_GetPowerStatusVMIError(t *testing.T) {
	vm := withPrintableStatus(
		builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
		kubevirtv1.VirtualMachineStatusUnknown,
	)
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)
	injectGetError(t, fakeVirtClient, "virtualmachineinstances")
	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		namespace:  testNamespace,
		name:       testVMName,
	}

	status, err := vmrm.GetPowerStatus(context.Background())
	require.ErrorContains(t, err, "verify get failed")
	require.False(t, status)
}

func TestVirtualMachineResourceManager_PowerOn(t *testing.T) {
	testCases := []struct {
		name          string
		vm            *kubevirtv1.VirtualMachine
		vmi           *kubevirtv1.VirtualMachineInstance // optional; present when StartRequest already consumed
		startErr      string                             // if non-empty, inject error on "start" subresource
		getErr        bool                               // if true, inject error on VM Get (verify step)
		wantErr       bool
		wantRetryable bool
		wantStart     bool
	}{
		{
			name:      "Power on a not-ready VM: Start succeeds → nil",
			vm:        builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
			wantStart: true,
		},
		{
			name: "Power on a Ready VM with Start error → nil (idempotent success)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(true).
				RunStrategy(kubevirtv1.RunStrategyAlways).
				Build(),
			startErr:  "VM is already running",
			wantStart: true,
		},
		{
			name: "Power on a Ready VM with Start error and RunStrategy=Halted → ErrRetryable (Stop→Start race)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(true).
				RunStrategy(kubevirtv1.RunStrategyHalted).
				Build(),
			startErr:      "VM is already running",
			wantErr:       true,
			wantRetryable: true,
			wantStart:     true,
		},
		{
			name:          "Power on a not-Ready VM with Start error → ErrRetryable (transitional state)",
			vm:            builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(false).Build(),
			startErr:      "VM is already running",
			wantErr:       true,
			wantRetryable: true,
			wantStart:     true,
		},
		{
			name:      "Power on when Get verify also fails → wrapped error, not retryable",
			vm:        builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(false).Build(),
			startErr:  "VM is already running",
			getErr:    true,
			wantErr:   true,
			wantStart: true,
		},
		{
			name: "Power on a not-Ready VM with Start error and RunStrategy=Always → nil (idempotent, VMI starting)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				Running(true).
				Build(),
			startErr:  "VM is already running",
			wantStart: true,
		},
		{
			name: "Power on a Ready Manual VM with pending StopRequest → ErrRetryable (stop in progress)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(true).
				RunStrategy(kubevirtv1.RunStrategyManual).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StopRequest}).
				Build(),
			startErr:      "VM is already running",
			wantErr:       true,
			wantRetryable: true,
			wantStart:     true,
		},
		{
			name: "Power on a not-Ready Manual VM with pending StartRequest → nil (on→on idempotent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyManual).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StartRequest}).
				Build(),
			startErr:  "unable to complete request: stop/start already underway",
			wantStart: true,
		},
		{
			name: "Power on a Ready RerunOnFailure VM with pending StopRequest → ErrRetryable (stop in progress)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(true).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StopRequest}).
				Build(),
			startErr:      "VM is already running",
			wantErr:       true,
			wantRetryable: true,
			wantStart:     true,
		},
		{
			name: "Power on a not-Ready RerunOnFailure VM with pending StartRequest → nil (on→on idempotent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StartRequest}).
				Build(),
			startErr:  "unable to complete request: stop/start already underway",
			wantStart: true,
		},
		{
			name: "Power on a not-Ready Manual VM with starting VMI (StartRequest consumed) → nil (on→on idempotent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyManual).
				Build(),
			vmi: builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).
				Phase(kubevirtv1.Scheduling).
				Build(),
			startErr:  "VM is already running",
			wantStart: true,
		},
		{
			name: "Power on a not-Ready RerunOnFailure VM with starting VMI (StartRequest consumed) → nil (on→on idempotent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				Build(),
			vmi: builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).
				Phase(kubevirtv1.Pending).
				Build(),
			startErr:  "VM is already running",
			wantStart: true,
		},
		{
			name: "Power on a RerunOnFailure VM with Failed VMI → ErrRetryable (not startable)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				Build(),
			vmi: builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).
				Phase(kubevirtv1.Failed).
				Build(),
			startErr:      "RerunOnFailure does not support starting VM from failed state",
			wantErr:       true,
			wantRetryable: true,
			wantStart:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objs := []runtime.Object{tc.vm}
			if tc.vmi != nil {
				objs = append(objs, tc.vmi)
			}
			fakeVirtClient := kubevirtfake.NewSimpleClientset(objs...)
			if tc.startErr != "" {
				injectSubresourceError(t, fakeVirtClient, "start", tc.startErr)
			}
			if tc.getErr {
				injectGetError(t, fakeVirtClient, "virtualmachines")
			}

			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				namespace:  testNamespace,
				name:       testVMName,
			}

			err := vmrm.PowerOn(context.Background())
			if tc.wantErr {
				require.Error(t, err)
				var retryable *ErrRetryable
				require.Equal(t, tc.wantRetryable, errors.As(err, &retryable),
					"retryable mismatch for err=%v", err)
			} else {
				require.NoError(t, err)
			}

			_, hasStart := findPutSubresourceAction(fakeVirtClient.Actions(), "start")
			require.Equal(t, tc.wantStart, hasStart, "start subresource action expectation")
		})
	}
}

func TestVirtualMachineResourceManager_PowerOff(t *testing.T) {
	testCases := []struct {
		name          string
		vm            *kubevirtv1.VirtualMachine
		stopErr       string // if non-empty, inject error on "stop" subresource
		getErr        bool   // if true, inject error on VM Get (verify step)
		wantErr       bool
		wantRetryable bool
		wantStop      bool
	}{
		{
			name:     "Power off a Running VM: Stop succeeds → nil",
			vm:       builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
			wantStop: true,
		},
		{
			name:     "Power off a not-Ready VM with Stop error → nil (idempotent success)",
			vm:       builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(false).Build(),
			stopErr:  "VM is not running",
			wantStop: true,
		},
		{
			name:          "Power off a Ready VM with Stop error → ErrRetryable (transitional state)",
			vm:            builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
			stopErr:       "VM is not running",
			wantErr:       true,
			wantRetryable: true,
			wantStop:      true,
		},
		{
			name:     "Power off when Get verify also fails → wrapped error, not retryable",
			vm:       builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
			stopErr:  "VM is not running",
			getErr:   true,
			wantErr:  true,
			wantStop: true,
		},
		{
			name: "Power off a stopped Manual VM → nil (idempotent, no start intent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyManual).
				Build(),
			stopErr:  "VM is not running",
			wantStop: true,
		},
		{
			name: "Power off a stopped Manual VM with pending StartRequest → ErrRetryable (start in progress)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyManual).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StartRequest}).
				Build(),
			stopErr:       "VM is not running",
			wantErr:       true,
			wantRetryable: true,
			wantStop:      true,
		},
		{
			name: "Power off a stopped RerunOnFailure VM → nil (idempotent, no start intent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				Build(),
			stopErr:  "VM is not running",
			wantStop: true,
		},
		{
			name: "Power off a stopped RerunOnFailure VM with pending StartRequest → ErrRetryable (start in progress)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StartRequest}).
				Build(),
			stopErr:       "VM is not running",
			wantErr:       true,
			wantRetryable: true,
			wantStop:      true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeVirtClient := kubevirtfake.NewSimpleClientset(tc.vm)
			if tc.stopErr != "" {
				injectSubresourceError(t, fakeVirtClient, "stop", tc.stopErr)
			}
			if tc.getErr {
				injectGetError(t, fakeVirtClient, "virtualmachines")
			}

			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				namespace:  testNamespace,
				name:       testVMName,
			}

			err := vmrm.PowerOff(context.Background())
			if tc.wantErr {
				require.Error(t, err)
				var retryable *ErrRetryable
				require.Equal(t, tc.wantRetryable, errors.As(err, &retryable),
					"retryable mismatch for err=%v", err)
			} else {
				require.NoError(t, err)
			}

			_, hasStop := findPutSubresourceAction(fakeVirtClient.Actions(), "stop")
			require.Equal(t, tc.wantStop, hasStop, "stop subresource action expectation")
		})
	}
}

func TestVirtualMachineResourceManager_ForcePowerOff(t *testing.T) {
	testCases := []struct {
		name          string
		vm            *kubevirtv1.VirtualMachine
		stopErr       string
		wantErr       bool
		wantRetryable bool
		wantStop      bool
	}{
		{
			name:     "Force power off a Ready VM: Stop succeeds → nil with gracePeriod=0",
			vm:       builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
			wantStop: true,
		},
		{
			name:     "Force power off a not-Ready VM with Stop error → nil (idempotent success)",
			vm:       builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(false).Build(),
			stopErr:  "VM is not running",
			wantStop: true,
		},
		{
			name:          "Force power off a Ready VM with Stop error → ErrRetryable (transitional state)",
			vm:            builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
			stopErr:       "VM is not running",
			wantErr:       true,
			wantRetryable: true,
			wantStop:      true,
		},
		{
			name: "Force power off a stopped Manual VM → nil (idempotent, no start intent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyManual).
				Build(),
			stopErr:  "VM is not running",
			wantStop: true,
		},
		{
			name: "Force power off a stopped Manual VM with pending StartRequest → ErrRetryable (start in progress)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyManual).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StartRequest}).
				Build(),
			stopErr:       "VM is not running",
			wantErr:       true,
			wantRetryable: true,
			wantStop:      true,
		},
		{
			name: "Force power off a stopped RerunOnFailure VM → nil (idempotent, no start intent)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				Build(),
			stopErr:  "VM is not running",
			wantStop: true,
		},
		{
			name: "Force power off a stopped RerunOnFailure VM with pending StartRequest → ErrRetryable (start in progress)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				Ready(false).
				RunStrategy(kubevirtv1.RunStrategyRerunOnFailure).
				WithStateChangeRequests(kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StartRequest}).
				Build(),
			stopErr:       "VM is not running",
			wantErr:       true,
			wantRetryable: true,
			wantStop:      true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeVirtClient := kubevirtfake.NewSimpleClientset(tc.vm)
			if tc.stopErr != "" {
				injectSubresourceError(t, fakeVirtClient, "stop", tc.stopErr)
			}

			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				namespace:  testNamespace,
				name:       testVMName,
			}

			err := vmrm.ForcePowerOff(context.Background())
			if tc.wantErr {
				require.Error(t, err)
				var retryable *ErrRetryable
				require.Equal(t, tc.wantRetryable, errors.As(err, &retryable),
					"retryable mismatch for err=%v", err)
			} else {
				require.NoError(t, err)
			}

			stopAction, hasStop := findPutSubresourceAction(fakeVirtClient.Actions(), "stop")
			require.Equal(t, tc.wantStop, hasStop, "stop subresource action expectation")
			if hasStop {
				stopOptions := requirePutActionOptions[kubevirtv1.StopOptions](t, stopAction, "stop")
				require.NotNil(t, stopOptions.GracePeriod)
				require.Zero(t, *stopOptions.GracePeriod, "ForcePowerOff should use gracePeriod=0")
			}
		})
	}
}

// injectSubresourceError makes the fake client return errMsg for PUTs to the
// given VM subresource (e.g. "start", "stop").
func injectSubresourceError(t *testing.T, c *kubevirtfake.Clientset, subresource, errMsg string) {
	t.Helper()
	c.PrependReactor("put", "virtualmachines", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == subresource {
			return true, nil, errors.New(errMsg)
		}
		return false, nil, nil
	})
}

// injectGetError prepends a reactor that fails VM Get calls, simulating a
// verify-state failure after the primary operation has already errored.
func injectGetError(t *testing.T, c *kubevirtfake.Clientset, resource string) {
	t.Helper()
	c.PrependReactor("get", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("verify get failed")
	})
}

func TestVirtualMachineResourceManager_PowerCycle(t *testing.T) {
	hook := logrustest.NewGlobal()
	defer hook.Reset()

	testCases := []struct {
		name                string
		vm                  *kubevirtv1.VirtualMachine
		vmi                 *kubevirtv1.VirtualMachineInstance
		restartErr          string
		deleteVMIOnRestart  bool
		wantErr             bool
		wantRetryable       bool
		expectedSubresource string
		// wantPath is the power_cycle field recorded on the access-log line;
		// empty when the plain restart path needs no explanation.
		wantPath                string
		wantSubresourceSequence []string
	}{
		{
			name: "Power cycle a running virtual machine should trigger VM restart",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
				kubevirtv1.VirtualMachineStatusRunning,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Running).Build(),
			expectedSubresource: "restart",
		},
		{
			name: "Power cycle while VMI exists but Ready=false should still restart (startup race)",
			// Soft→on→reset race: VMI is already present/starting while
			// VM.Status.Ready is still false. Falling back to PowerOn is a
			// silent no-op under RunStrategyAlways and swallows the reset.
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).
					Ready(false).
					RunStrategy(kubevirtv1.RunStrategyAlways).
					Build(),
				kubevirtv1.VirtualMachineStatusStarting,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Scheduling).Build(),
			expectedSubresource: "restart",
			wantPath:            "restart",
		},
		{
			name: "Power cycle with ambiguous VM and unknown VMI phase restarts",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).
					Ready(false).
					RunStrategy(kubevirtv1.RunStrategyAlways).
					Build(),
				kubevirtv1.VirtualMachineStatusUnknown,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Unknown).Build(),
			expectedSubresource: "restart",
			wantPath:            "restart",
		},
		{
			name: "Power cycle a halted virtual machine should trigger VM start",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
				kubevirtv1.VirtualMachineStatusStopped,
			),
			vmi:                 nil,
			expectedSubresource: "start",
			wantPath:            "power_on",
		},
		{
			name: "Restart fails with Stop+Start queued → nil (idempotent restart underway)",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).
					Ready(true).
					WithStateChangeRequests(
						kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StopRequest},
						kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StartRequest},
					).
					Build(),
				kubevirtv1.VirtualMachineStatusRunning,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Running).Build(),
			restartErr:          "unable to complete request: stop/start already underway",
			expectedSubresource: "restart",
		},
		{
			name: "Restart fails with only StopRequest → ErrRetryable (soft-off in progress)",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).
					Ready(true).
					WithStateChangeRequests(
						kubevirtv1.VirtualMachineStateChangeRequest{Action: kubevirtv1.StopRequest},
					).
					Build(),
				kubevirtv1.VirtualMachineStatusStopping,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Running).Build(),
			restartErr:          "unable to complete request: stop/start already underway",
			wantErr:             true,
			wantRetryable:       true,
			expectedSubresource: "restart",
		},
		{
			name: "Restart fails while non-final VMI present → ErrRetryable (transitional)",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
				kubevirtv1.VirtualMachineStatusRunning,
			),
			vmi: builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).
				Phase(kubevirtv1.Running).
				Build(),
			restartErr:          "conflict",
			wantErr:             true,
			wantRetryable:       true,
			expectedSubresource: "restart",
		},
		{
			name: "Restart fails after VMI disappears → fall back to PowerOn",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
				kubevirtv1.VirtualMachineStatusRunning,
			),
			vmi:                     builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Running).Build(),
			restartErr:              "VM is not running",
			deleteVMIOnRestart:      true,
			expectedSubresource:     "start",
			wantPath:                "power_on",
			wantSubresourceSequence: []string{"restart", "start"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hook.Reset()
			fakeVirtClient := kubevirtfake.NewSimpleClientset(tc.vm)
			if tc.vmi != nil {
				err := fakeVirtClient.Tracker().Add(tc.vmi)
				require.NoError(t, err, "Mock resource should add into fake client tracker")
			}
			if tc.deleteVMIOnRestart {
				fakeVirtClient.PrependReactor("put", "virtualmachines", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() != "restart" {
						return false, nil, nil
					}
					if err := fakeVirtClient.Tracker().Delete(
						kubevirtv1.SchemeGroupVersion.WithResource("virtualmachineinstances"),
						testNamespace,
						testVMName,
					); err != nil {
						return true, nil, err
					}
					return true, nil, errors.New(tc.restartErr)
				})
			} else if tc.restartErr != "" {
				injectSubresourceError(t, fakeVirtClient, "restart", tc.restartErr)
			}

			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				namespace:  testNamespace,
				name:       testVMName,
			}

			ctx := accesslog.Start(context.Background(), "test")
			err := vmrm.PowerCycle(ctx)
			if tc.wantErr {
				require.Error(t, err)
				var retryable *ErrRetryable
				require.Equal(t, tc.wantRetryable, errors.As(err, &retryable))
			} else {
				require.NoError(t, err)
			}
			requirePutSubresourceAction(t, fakeVirtClient.Actions(), tc.expectedSubresource)
			if tc.wantSubresourceSequence != nil {
				var gotSequence []string
				for _, action := range fakeVirtClient.Actions() {
					if action.GetVerb() == "put" {
						gotSequence = append(gotSequence, action.GetSubresource())
					}
				}
				require.Equal(t, tc.wantSubresourceSequence, gotSequence)
			}

			accesslog.Emit(ctx, logrus.InfoLevel, "test", nil, nil)
			gotPath, _ := hook.LastEntry().Data["power_cycle"].(string)
			require.Equal(t, tc.wantPath, gotPath)
		})
	}
}

func TestVirtualMachineResourceManager_ForcePowerCycle(t *testing.T) {
	testCases := []struct {
		name                string
		vm                  *kubevirtv1.VirtualMachine
		vmi                 *kubevirtv1.VirtualMachineInstance
		expectedSubresource string
	}{
		{
			name: "Force power cycle a running virtual machine should trigger immediate VM restart",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).Ready(true).Build(),
				kubevirtv1.VirtualMachineStatusRunning,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Running).Build(),
			expectedSubresource: "restart",
		},
		{
			name: "Force power cycle while VMI exists but Ready=false should still restart (startup race)",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).
					Ready(false).
					RunStrategy(kubevirtv1.RunStrategyAlways).
					Build(),
				kubevirtv1.VirtualMachineStatusStarting,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Scheduling).Build(),
			expectedSubresource: "restart",
		},
		{
			name: "Force power cycle with ambiguous VM and unknown VMI phase restarts",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).
					Ready(false).
					RunStrategy(kubevirtv1.RunStrategyAlways).
					Build(),
				kubevirtv1.VirtualMachineStatusUnknown,
			),
			vmi:                 builder.NewVirtualMachineInstanceBuilder(testNamespace, testVMName).Phase(kubevirtv1.Unknown).Build(),
			expectedSubresource: "restart",
		},
		{
			name: "Force power cycle a halted virtual machine should trigger VM start",
			vm: withPrintableStatus(
				builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
				kubevirtv1.VirtualMachineStatusStopped,
			),
			expectedSubresource: "start",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeVirtClient := kubevirtfake.NewSimpleClientset(tc.vm)
			if tc.vmi != nil {
				err := fakeVirtClient.Tracker().Add(tc.vmi)
				require.NoError(t, err, "Mock resource should add into fake client tracker")
			}

			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				namespace:  testNamespace,
				name:       testVMName,
			}

			err := vmrm.ForcePowerCycle(context.Background())
			require.NoError(t, err)

			powerAction := requirePutSubresourceAction(t, fakeVirtClient.Actions(), tc.expectedSubresource)

			if tc.expectedSubresource == "restart" {
				restartOptions := requirePutActionOptions[kubevirtv1.RestartOptions](t, powerAction, "restart")
				require.NotNil(t, restartOptions.GracePeriodSeconds)
				require.Zero(t, *restartOptions.GracePeriodSeconds)
			}
		})
	}
}

func TestBuildBootOrderPatch(t *testing.T) {
	testCases := []struct {
		name     string
		ordered  []deviceGroup
		expected []map[string]any
	}{
		{
			name:     "empty groups → no operations",
			ordered:  []deviceGroup{},
			expected: []map[string]any{},
		},
		{
			name: "single group, single device → one op with bootOrder=1",
			ordered: []deviceGroup{
				{"disk", "/spec/template/spec/domain/devices/disks", []int{0}},
			},
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/0/bootOrder", "value": uint(1)},
			},
		},
		{
			name: "single group, multiple devices → sequential orders",
			ordered: []deviceGroup{
				{"disk", "/spec/template/spec/domain/devices/disks", []int{0, 2}},
			},
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/0/bootOrder", "value": uint(1)},
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/2/bootOrder", "value": uint(2)},
			},
		},
		{
			name: "multiple groups → sequential orders across groups",
			ordered: []deviceGroup{
				{"disk", "/spec/template/spec/domain/devices/disks", []int{0, 1}},
				{"interface", "/spec/template/spec/domain/devices/interfaces", []int{0}},
			},
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/0/bootOrder", "value": uint(1)},
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/1/bootOrder", "value": uint(2)},
				{"op": "add", "path": "/spec/template/spec/domain/devices/interfaces/0/bootOrder", "value": uint(3)},
			},
		},
		{
			name: "group with empty indices → skipped (no ops)",
			ordered: []deviceGroup{
				{"disk", "/spec/template/spec/domain/devices/disks", []int{0}},
				{"interface", "/spec/template/spec/domain/devices/interfaces", []int{}},
				{"disk", "/spec/template/spec/domain/devices/disks", []int{1}},
			},
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/0/bootOrder", "value": uint(1)},
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/1/bootOrder", "value": uint(2)},
			},
		},
		{
			name: "PXE boot order: interfaces first, then disks, then cdroms",
			ordered: []deviceGroup{
				{"interface", "/spec/template/spec/domain/devices/interfaces", []int{0, 1}},
				{"disk", "/spec/template/spec/domain/devices/disks", []int{0}},
				{"disk", "/spec/template/spec/domain/devices/disks", []int{1}},
			},
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/devices/interfaces/0/bootOrder", "value": uint(1)},
				{"op": "add", "path": "/spec/template/spec/domain/devices/interfaces/1/bootOrder", "value": uint(2)},
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/0/bootOrder", "value": uint(3)},
				{"op": "add", "path": "/spec/template/spec/domain/devices/disks/1/bootOrder", "value": uint(4)},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := buildBootOrderPatch(tc.ordered)
			require.Equal(t, tc.expected, result)
		})
	}
}

func TestVirtualMachineResourceManager_SetBootDevice(t *testing.T) {
	testCases := []struct {
		name        string
		vm          *kubevirtv1.VirtualMachine
		bootDevice  BootDevice
		expectedVM  *kubevirtv1.VirtualMachine
		shouldError bool
	}{
		// --- HDD boot ---
		{
			name:        "HDD: single disk → bootOrder 1",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk", nil).Build(),
			bootDevice:  BootDeviceHdd,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk", util.Ptr[uint](1)).Build(),
			shouldError: false,
		},
		{
			name:        "HDD: multiple disks → sequential orders, disk first",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk-1", nil).WithDisk("disk-2", nil).Build(),
			bootDevice:  BootDeviceHdd,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk-1", util.Ptr[uint](1)).WithDisk("disk-2", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name:        "HDD: disk + interface → disk=1, iface=2",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk", nil).WithInterface("iface", nil).Build(),
			bootDevice:  BootDeviceHdd,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk", util.Ptr[uint](1)).WithInterface("iface", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name: "HDD: disk + cdrom + iface → disk=1, iface=2, cdrom=3 (disks first, then NICs, then CDROMs)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithDisk("disk", nil).WithCDRomDisk("cd", nil).WithInterface("iface", nil).Build(),
			bootDevice: BootDeviceHdd,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithDisk("disk", util.Ptr[uint](1)).WithCDRomDisk("cd", util.Ptr[uint](3)).WithInterface("iface", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name: "HDD: pre-existing boot orders overwritten (disk=2, iface=1 → disk=1, iface=2)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithDisk("disk", util.Ptr[uint](2)).WithInterface("iface", util.Ptr[uint](1)).Build(),
			bootDevice: BootDeviceHdd,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithDisk("disk", util.Ptr[uint](1)).WithInterface("iface", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name:        "HDD: no bootable devices → error",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
			bootDevice:  BootDeviceHdd,
			shouldError: true,
		},
		{
			name:        "HDD: only CDROMs → error (no regular disks)",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithCDRomDisk("cd", nil).Build(),
			bootDevice:  BootDeviceHdd,
			shouldError: true,
		},
		{
			name:        "HDD: only interfaces → error (no disks)",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithInterface("iface", nil).Build(),
			bootDevice:  BootDeviceHdd,
			shouldError: true,
		},
		// --- PXE boot ---
		{
			name:        "PXE: single interface → bootOrder 1",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithInterface("iface", nil).Build(),
			bootDevice:  BootDevicePxe,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithInterface("iface", util.Ptr[uint](1)).Build(),
			shouldError: false,
		},
		{
			name:        "PXE: multiple interfaces → sequential orders",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithInterface("iface-1", nil).WithInterface("iface-2", nil).Build(),
			bootDevice:  BootDevicePxe,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithInterface("iface-1", util.Ptr[uint](1)).WithInterface("iface-2", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name:        "PXE: iface + disk → iface=1, disk=2",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithInterface("iface", nil).WithDisk("disk", nil).Build(),
			bootDevice:  BootDevicePxe,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithInterface("iface", util.Ptr[uint](1)).WithDisk("disk", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name: "PXE: iface + disk + cdrom → iface=1, disk=2, cdrom=3",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithInterface("iface", nil).WithDisk("disk", nil).WithCDRomDisk("cd", nil).Build(),
			bootDevice: BootDevicePxe,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithInterface("iface", util.Ptr[uint](1)).WithDisk("disk", util.Ptr[uint](2)).WithCDRomDisk("cd", util.Ptr[uint](3)).Build(),
			shouldError: false,
		},
		{
			name: "PXE: pre-existing boot orders overwritten (iface=2, disk=1 → iface=1, disk=2)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithInterface("iface", util.Ptr[uint](2)).WithDisk("disk", util.Ptr[uint](1)).Build(),
			bootDevice: BootDevicePxe,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithInterface("iface", util.Ptr[uint](1)).WithDisk("disk", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name: "PXE: iface + cdrom only (no regular disks) → iface=1, cdrom=2",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithInterface("iface", nil).WithCDRomDisk("cd", nil).Build(),
			bootDevice: BootDevicePxe,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithInterface("iface", util.Ptr[uint](1)).WithCDRomDisk("cd", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name:        "PXE: no interfaces → error",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk", nil).Build(),
			bootDevice:  BootDevicePxe,
			shouldError: true,
		},
		{
			name:        "PXE: no devices → error",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
			bootDevice:  BootDevicePxe,
			shouldError: true,
		},
		// --- CD-ROM boot ---
		{
			name:        "CD: single cdrom → bootOrder 1",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithCDRomDisk("cd", nil).Build(),
			bootDevice:  BootDeviceCd,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithCDRomDisk("cd", util.Ptr[uint](1)).Build(),
			shouldError: false,
		},
		{
			name:        "CD: cdrom + disk → cdrom=1, disk=2",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithCDRomDisk("cd", nil).WithDisk("disk", nil).Build(),
			bootDevice:  BootDeviceCd,
			expectedVM:  builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithCDRomDisk("cd", util.Ptr[uint](1)).WithDisk("disk", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name: "CD: cdrom + disk + iface → cdrom=1, disk=2, iface=3",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithCDRomDisk("cd", nil).WithDisk("disk", nil).WithInterface("iface", nil).Build(),
			bootDevice: BootDeviceCd,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithCDRomDisk("cd", util.Ptr[uint](1)).WithDisk("disk", util.Ptr[uint](2)).WithInterface("iface", util.Ptr[uint](3)).Build(),
			shouldError: false,
		},
		{
			name: "CD: pre-existing boot orders overwritten (disk=1, cdrom=nil → cdrom=1, disk=2)",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithDisk("disk", util.Ptr[uint](1)).WithCDRomDisk("cd", nil).Build(),
			bootDevice: BootDeviceCd,
			// Device order is unchanged by Patch; only bootOrder values change.
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithDisk("disk", util.Ptr[uint](2)).WithCDRomDisk("cd", util.Ptr[uint](1)).Build(),
			shouldError: false,
		},
		{
			name: "CD: multiple cdroms + disk + iface → cdrom1=1, cdrom2=2, disk=3, iface=4",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithCDRomDisk("cd1", nil).WithCDRomDisk("cd2", nil).
				WithDisk("disk", nil).WithInterface("iface", nil).Build(),
			bootDevice: BootDeviceCd,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithCDRomDisk("cd1", util.Ptr[uint](1)).WithCDRomDisk("cd2", util.Ptr[uint](2)).
				WithDisk("disk", util.Ptr[uint](3)).WithInterface("iface", util.Ptr[uint](4)).Build(),
			shouldError: false,
		},
		{
			name: "CD: cdrom + iface only (no regular disks) → cdrom=1, iface=2",
			vm: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithCDRomDisk("cd", nil).WithInterface("iface", nil).Build(),
			bootDevice: BootDeviceCd,
			expectedVM: builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithCDRomDisk("cd", util.Ptr[uint](1)).WithInterface("iface", util.Ptr[uint](2)).Build(),
			shouldError: false,
		},
		{
			name:        "CD: no cdrom → error",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithDisk("disk", nil).Build(),
			bootDevice:  BootDeviceCd,
			shouldError: true,
		},
		{
			name:        "CD: no devices → error",
			vm:          builder.NewVirtualMachineBuilder(testNamespace, testVMName).Build(),
			bootDevice:  BootDeviceCd,
			shouldError: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeVirtClient := kubevirtfake.NewSimpleClientset(tc.vm)
			fakeBMCClient := newTestBMCClient(newTestBMC())

			vmrm := &VirtualMachineResourceManager{
				virtClient: fakeVirtClient,
				store:      NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
				namespace:  testNamespace,
				name:       testVMName,
			}

			err := vmrm.SetBootDevice(context.Background(), tc.bootDevice, &BootOptions{Mode: BootModePersistent})
			if tc.shouldError {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)

			vm, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).Get(context.TODO(), testVMName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.expectedVM, vm)
		})
	}
}

func TestVirtualMachineResourceManager_BootOverrideStatus(t *testing.T) {
	fakeBMCClient := newTestBMCClient(newTestBMC())
	vmrm := &VirtualMachineResourceManager{
		store:     NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
		namespace: testNamespace,
	}

	override := &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMUID:      "test-vm-uid",
		VMIUID:     "test-uid",
		BootOrders: map[string]uint{"disk:root": 1, "interface:default": 0},
	}
	require.NoError(t, vmrm.store.SaveBootOverride(context.Background(), override))

	saved, err := vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Equal(t, override.Mode, saved.Mode)
	require.Equal(t, override.VMUID, saved.VMUID)
	require.Equal(t, override.VMIUID, saved.VMIUID)
	require.Equal(t, override.BootOrders, saved.BootOrders)

	require.NoError(t, vmrm.store.ClearBootOverride(context.Background()))
	saved, err = vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Nil(t, saved)
}

func TestVirtualMachineResourceManager_GetBootFlagsPropagatesVMAndStateErrors(t *testing.T) {
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(),
		store:      &failingStateStore{},
		namespace:  testNamespace,
		name:       testVMName,
	}
	_, err := vmrm.GetBootFlags(context.Background())
	require.ErrorContains(t, err, "failed to get VM")

	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", util.Ptr[uint](1)).
		Build()
	stateErr := errors.New("state unavailable")
	vmrm.virtClient = kubevirtfake.NewSimpleClientset(vm)
	vmrm.store = &failingStateStore{getErr: stateErr}
	_, err = vmrm.GetBootFlags(context.Background())
	require.ErrorIs(t, err, stateErr)
}

func TestVirtualMachineResourceManager_GetBootFlagsTreatsMissingBootOrderAsNoOverride(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", nil).
		Build()
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm),
		store: &failingStateStore{override: &bmcv1.BootOverrideStatus{
			Mode:  bmcv1.BootOverrideModePersistent,
			VMUID: "vm-uid",
		}},
		namespace: testNamespace,
		name:      testVMName,
	}

	state, err := vmrm.GetBootFlags(context.Background())
	require.NoError(t, err)
	require.False(t, state.OverrideActive)
	require.Empty(t, state.BootDevice)
}

func TestVirtualMachineResourceManager_SetBootDevicePersistsBeforePatchingVM(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", util.Ptr[uint](1)).
		WithInterface("iface", util.Ptr[uint](2)).
		Build()
	vm.UID = types.UID("vm-uid")
	virtClient := kubevirtfake.NewSimpleClientset(vm)
	store := &failingStateStore{saveErr: errors.New("persistence unavailable")}
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	err := vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModeOneshot})
	require.ErrorContains(t, err, "persistence unavailable")

	unchanged, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](1), unchanged.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
	require.Equal(t, util.Ptr[uint](2), unchanged.Spec.Template.Spec.Domain.Devices.Interfaces[0].BootOrder)

	store.saveErr = nil
	require.NoError(t, vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModeOneshot}))
	require.Equal(t, map[string]uint{
		"disk:disk":       1,
		"interface:iface": 2,
	}, store.override.BootOrders)
}

func TestVirtualMachineResourceManager_SetBootDeviceRestoresStateWhenPatchFails(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", util.Ptr[uint](1)).
		WithInterface("iface", util.Ptr[uint](2)).
		Build()
	vm.UID = types.UID("vm-uid")
	virtClient := kubevirtfake.NewSimpleClientset(vm)
	virtClient.PrependReactor("patch", "virtualmachines", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("patch rejected")
	})
	previous := &bmcv1.BootOverrideStatus{
		Mode:  bmcv1.BootOverrideModePersistent,
		VMUID: string(vm.UID),
	}
	store := &failingStateStore{override: previous.DeepCopy()}
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	err := vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModeOneshot})
	require.ErrorContains(t, err, "patch rejected")
	require.Equal(t, previous, store.override)
}

func TestVirtualMachineResourceManager_SetBootDevicePersistentSavesOverrideMarker(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", nil).
		WithInterface("iface", nil).
		Build()
	vm.UID = types.UID("vm-uid")
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)

	fakeBMCClient := newTestBMCClient(newTestBMC())

	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		store:      NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
		namespace:  testNamespace,
		name:       testVMName,
	}

	require.NoError(t, vmrm.store.SaveBootOverride(context.Background(), &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		BootOrders: map[string]uint{"disk:disk": 1},
	}))
	saved, err := vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.NotNil(t, saved)

	err = vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModePersistent})
	require.NoError(t, err)

	// Persistent override overwrites the oneshot backup with a marker.
	saved, err = vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, bmcv1.BootOverrideModePersistent, saved.Mode)
	require.Nil(t, saved.BootOrders)
}

func TestVirtualMachineResourceManager_OneshotOverwritesPersistentMarker(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", nil).
		WithInterface("iface", nil).
		Build()
	vm.UID = types.UID("vm-uid")
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)

	fakeBMCClient := newTestBMCClient(newTestBMC())

	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		store:      NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
		namespace:  testNamespace,
		name:       testVMName,
	}

	require.NoError(t, vmrm.store.SaveBootOverride(context.Background(), &bmcv1.BootOverrideStatus{
		Mode:  bmcv1.BootOverrideModePersistent,
		VMUID: string(vm.UID),
	}))
	saved, err := vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Equal(t, bmcv1.BootOverrideModePersistent, saved.Mode)

	// A oneshot overwrites the persistent marker with a fresh backup.
	err = vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModeOneshot})
	require.NoError(t, err)

	saved, err = vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, bmcv1.BootOverrideModeOneshot, saved.Mode)
	require.NotNil(t, saved.BootOrders)
	require.Contains(t, saved.BootOrders, "disk:disk")
	require.Contains(t, saved.BootOrders, "interface:iface")
}

func TestVirtualMachineResourceManager_SetBootDeviceAllowsFirmwareTemplateChangeOnRunningVM(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", nil).
		WithInterface("iface", nil).
		Ready(true).
		Build()
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)
	fakeBMCClient := newTestBMCClient(newTestBMC())

	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		store:      NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
		namespace:  testNamespace,
		name:       testVMName,
	}

	err := vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModeOneshot, EFIBoot: util.Ptr(true)})
	require.NoError(t, err)

	saved, err := vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Empty(t, saved.VMIUID, "VMIUID should be empty because no VMI exists in the test") // VM was not running
	require.Equal(t, bmcv1.FirmwareTypeLegacy, saved.OriginalFirmware)
	require.True(t, saved.FirmwareOverridden)
	require.Equal(t, &bmcv1.BootloaderBackup{}, saved.OriginalBootloader)
	require.Contains(t, saved.BootOrders, "disk:disk")
	require.Zero(t, saved.BootOrders["disk:disk"], "0 means device existed without bootOrder")
	require.Contains(t, saved.BootOrders, "interface:iface")
	require.Zero(t, saved.BootOrders["interface:iface"], "0 means device existed without bootOrder")

	updatedVM, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.TODO(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot)
	require.False(t, *updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Devices.Interfaces[0].BootOrder)

	require.NoError(t, vmrm.ClearBootOverrides(context.Background()))
	restoredVM, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Nil(t, restoredVM.Spec.Template.Spec.Domain.Firmware.Bootloader)
}

func TestVirtualMachineResourceManager_DoubleOneshotPreservesOriginalBackup(t *testing.T) {
	// Two back-to-back oneshots before reboot must keep the ORIGINAL
	// backup, not the intermediate state left by the first oneshot.
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", util.Ptr[uint](1)).
		WithCDRomDisk("cdrom", util.Ptr[uint](3)).
		WithInterface("iface", util.Ptr[uint](2)).
		Build()
	vm.UID = types.UID("vm-uid")
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)
	fakeBMCClient := newTestBMCClient(newTestBMC())

	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		store:      NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
		namespace:  testNamespace,
		name:       testVMName,
	}

	err := vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModeOneshot})
	require.NoError(t, err)

	backup, err := vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.NotNil(t, backup)
	require.False(t, backup.FirmwareOverridden)
	require.Equal(t, uint(1), backup.BootOrders["disk:disk"])
	require.Equal(t, uint(2), backup.BootOrders["interface:iface"])
	require.Equal(t, uint(3), backup.BootOrders["cdrom:cdrom"])

	updatedVM, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.TODO(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	disks := updatedVM.Spec.Template.Spec.Domain.Devices.Disks
	ifaces := updatedVM.Spec.Template.Spec.Domain.Devices.Interfaces
	require.Equal(t, util.Ptr[uint](2), disks[0].BootOrder)  // disk
	require.Equal(t, util.Ptr[uint](3), disks[1].BootOrder)  // cdrom
	require.Equal(t, util.Ptr[uint](1), ifaces[0].BootOrder) // iface (PXE first)

	err = vmrm.SetBootDevice(context.Background(), BootDeviceCd, &BootOptions{Mode: BootModeOneshot})
	require.NoError(t, err)

	// The backup must still hold the original order, not the PXE state.
	backup, err = vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.NotNil(t, backup)
	require.Equal(t, uint(1), backup.BootOrders["disk:disk"],
		"original disk boot order must be preserved")
	require.Equal(t, uint(2), backup.BootOrders["interface:iface"],
		"original iface boot order must be preserved")
	require.Equal(t, uint(3), backup.BootOrders["cdrom:cdrom"],
		"original cdrom boot order must be preserved")

	updatedVM, err = fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.TODO(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	disks = updatedVM.Spec.Template.Spec.Domain.Devices.Disks
	ifaces = updatedVM.Spec.Template.Spec.Domain.Devices.Interfaces
	require.Equal(t, util.Ptr[uint](2), disks[0].BootOrder)  // disk
	require.Equal(t, util.Ptr[uint](1), disks[1].BootOrder)  // cdrom (CDROM first)
	require.Equal(t, util.Ptr[uint](3), ifaces[0].BootOrder) // iface
}

func TestVirtualMachineResourceManager_DoubleOneshotRestoresLateFirmwareChange(t *testing.T) {
	// The firmware change arrives in the SECOND oneshot: the backup taken
	// on the first must already hold the original firmware, or it would
	// never be restored.
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", util.Ptr[uint](1)).
		WithCDRomDisk("cdrom", util.Ptr[uint](2)).
		WithInterface("iface", util.Ptr[uint](3)).
		Build()
	originalBootloader := &kubevirtv1.Bootloader{
		BIOS: &kubevirtv1.BIOS{UseSerial: util.Ptr(true)},
	}
	vm.Spec.Template.Spec.Domain.Firmware = &kubevirtv1.Firmware{Bootloader: originalBootloader}
	vm.UID = types.UID("vm-uid")
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)
	fakeBMCClient := newTestBMCClient(newTestBMC())

	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		store:      NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
		namespace:  testNamespace,
		name:       testVMName,
	}

	require.NoError(t, vmrm.SetBootDevice(context.Background(), BootDevicePxe, &BootOptions{Mode: BootModeOneshot}))
	backup, err := vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Equal(t, bmcv1.FirmwareTypeLegacy, backup.OriginalFirmware,
		"firmware must be recorded even when the first oneshot does not change it")
	require.False(t, backup.FirmwareOverridden)
	require.Equal(t, &bmcv1.BootloaderBackup{
		BIOS: &bmcv1.BIOSBootloaderBackup{UseSerial: util.Ptr(true)},
	}, backup.OriginalBootloader)

	require.NoError(t, vmrm.SetBootDevice(context.Background(), BootDeviceCd, &BootOptions{Mode: BootModeOneshot, EFIBoot: util.Ptr(true)}))

	updatedVM, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.TODO(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware)

	backup, err = vmrm.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Equal(t, bmcv1.FirmwareTypeLegacy, backup.OriginalFirmware,
		"original BIOS firmware must survive the second oneshot")
	require.True(t, backup.FirmwareOverridden)
	require.Equal(t, &bmcv1.BootloaderBackup{
		BIOS: &bmcv1.BIOSBootloaderBackup{UseSerial: util.Ptr(true)},
	}, backup.OriginalBootloader, "the first bootloader snapshot must survive repeated oneshots")

	require.NoError(t, vmrm.ClearBootOverrides(context.Background()))
	restoredVM, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, originalBootloader, restoredVM.Spec.Template.Spec.Domain.Firmware.Bootloader)
}

func TestVirtualMachineResourceManager_OneshotRestoresEFIBootloader(t *testing.T) {
	tests := []struct {
		name string
		efi  *kubevirtv1.EFI
	}{
		{name: "unset optional fields", efi: &kubevirtv1.EFI{}},
		{name: "persistent only", efi: &kubevirtv1.EFI{Persistent: util.Ptr(true)}},
		{name: "secure boot only", efi: &kubevirtv1.EFI{SecureBoot: util.Ptr(false)}},
		{name: "explicit secure boot and persistent", efi: &kubevirtv1.EFI{
			SecureBoot: util.Ptr(true),
			Persistent: util.Ptr(false),
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
				WithDisk("disk", util.Ptr[uint](1)).
				Build()
			originalBootloader := &kubevirtv1.Bootloader{EFI: tc.efi}
			vm.Spec.Template.Spec.Domain.Firmware = &kubevirtv1.Firmware{Bootloader: originalBootloader}
			vm.UID = types.UID("vm-uid")
			virtClient := kubevirtfake.NewSimpleClientset(vm)
			vmrm := &VirtualMachineResourceManager{
				virtClient: virtClient,
				store:      NewClusterStateStore(newTestBMCClient(newTestBMC()), testNamespace, testBMCName),
				namespace:  testNamespace,
				name:       testVMName,
			}

			require.NoError(t, vmrm.SetBootDevice(context.Background(), BootDeviceHdd, &BootOptions{
				Mode: BootModeOneshot, EFIBoot: util.Ptr(false),
			}))
			switchedVM, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
				Get(context.Background(), testVMName, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, switchedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.BIOS)
			require.Nil(t, switchedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI)

			require.NoError(t, vmrm.ClearBootOverrides(context.Background()))
			restoredVM, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
				Get(context.Background(), testVMName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, originalBootloader, restoredVM.Spec.Template.Spec.Domain.Firmware.Bootloader)
		})
	}
}

func TestBuildBootOrderRestorePatch_SkipsUnchangedFirmware(t *testing.T) {
	// No oneshot changed firmware: restore must not materialize an
	// explicit firmware section on a VM that had firmware unset.
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("disk", util.Ptr[uint](2)).
		Build()
	backup := &bmcv1.BootOverrideStatus{
		Mode:             bmcv1.BootOverrideModeOneshot,
		BootOrders:       map[string]uint{"disk:disk": 1},
		OriginalFirmware: bmcv1.FirmwareTypeLegacy,
	}

	for _, op := range BuildBootOrderRestorePatch(vm, backup) {
		require.NotContains(t, op["path"], "firmware")
	}
}

func TestBuildBootOrderRestorePatch_FirmwareOverrideControlsFullRestore(t *testing.T) {
	tests := []struct {
		name               string
		firmwareOverridden bool
		currentUEFI        bool
		wantOps            []map[string]any
	}{
		{
			name:               "target-only preserves later firmware edits",
			firmwareOverridden: false,
			wantOps:            nil,
		},
		{
			name:               "target-only preserves later firmware type edits",
			firmwareOverridden: false,
			currentUEFI:        true,
			wantOps:            nil,
		},
		{
			name:               "firmware override restores original settings at the same type",
			firmwareOverridden: true,
			wantOps: []map[string]any{{
				"op":   "replace",
				"path": "/spec/template/spec/domain/firmware/bootloader",
				"value": map[string]any{
					"bios": map[string]any{"useSerial": false},
				},
			}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithTemplate().Build()
			vm.Spec.Template.Spec.Domain.Firmware = &kubevirtv1.Firmware{
				Bootloader: &kubevirtv1.Bootloader{BIOS: &kubevirtv1.BIOS{UseSerial: util.Ptr(true)}},
			}
			if tc.currentUEFI {
				vm.Spec.Template.Spec.Domain.Firmware.Bootloader = &kubevirtv1.Bootloader{EFI: &kubevirtv1.EFI{}}
			}
			backup := &bmcv1.BootOverrideStatus{
				Mode:               bmcv1.BootOverrideModeOneshot,
				OriginalFirmware:   bmcv1.FirmwareTypeLegacy,
				FirmwareOverridden: tc.firmwareOverridden,
				OriginalBootloader: &bmcv1.BootloaderBackup{
					BIOS: &bmcv1.BIOSBootloaderBackup{UseSerial: util.Ptr(false)},
				},
			}

			require.Equal(t, tc.wantOps, BuildBootOrderRestorePatch(vm, backup))
		})
	}
}

func TestBuildBootOrderRestorePatch_LegacyFirmwareFallback(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithTemplate().Build()
	vm.Spec.Template.Spec.Domain.Firmware = &kubevirtv1.Firmware{
		Bootloader: &kubevirtv1.Bootloader{EFI: &kubevirtv1.EFI{
			SecureBoot: util.Ptr(true),
			Persistent: util.Ptr(true),
		}},
	}
	backup := &bmcv1.BootOverrideStatus{
		Mode:             bmcv1.BootOverrideModeOneshot,
		OriginalFirmware: bmcv1.FirmwareTypeLegacy,
	}

	require.Equal(t, []map[string]any{
		{"op": "add", "path": "/spec/template/spec/domain/firmware/bootloader/bios", "value": map[string]any{}},
		{"op": "remove", "path": "/spec/template/spec/domain/firmware/bootloader/efi"},
	}, BuildBootOrderRestorePatch(vm, backup))
}

func TestVirtualMachineResourceManager_SetFirmwareMode(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithTemplate().Build()
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)

	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		store:      &failingStateStore{},
		namespace:  testNamespace,
		name:       testVMName,
	}

	err := vmrm.SetFirmwareMode(context.Background(), FirmwareModeUEFI)
	require.NoError(t, err)

	updatedVM, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.TODO(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot)
	require.False(t, *updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot)

	err = vmrm.SetFirmwareMode(context.Background(), FirmwareModeLegacy)
	require.NoError(t, err)

	updatedVM, err = fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.TODO(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.BIOS)
	require.Nil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI)
}

func TestVirtualMachineResourceManager_SetFirmwareModeRejectsReplacedVM(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithTemplate().Build()
	vm.UID = types.UID("vm-original")
	virtClient := kubevirtfake.NewSimpleClientset(vm)
	replacement := vm.DeepCopy()
	replacement.UID = types.UID("vm-replacement")

	virtClient.PrependReactor("patch", "virtualmachines", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction).GetPatch()
		require.Contains(t, string(patch), `"/metadata/uid"`)
		require.Contains(t, string(patch), `"vm-original"`)

		tracker := virtClient.Tracker()
		require.NoError(t, tracker.Delete(action.GetResource(), testNamespace, testVMName))
		require.NoError(t, tracker.Create(action.GetResource(), replacement, testNamespace))
		return false, nil, nil
	})
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      &failingStateStore{},
		namespace:  testNamespace,
		name:       testVMName,
	}

	err := vmrm.SetFirmwareMode(context.Background(), FirmwareModeUEFI)
	require.Error(t, err)

	current, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.UID)
	require.Nil(t, current.Spec.Template.Spec.Domain.Firmware)
}

func TestVirtualMachineResourceManager_SetFirmwareModeMarksActiveOneshot(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](1)).
		Build()
	originalBootloader := &kubevirtv1.Bootloader{BIOS: &kubevirtv1.BIOS{UseSerial: util.Ptr(true)}}
	vm.Spec.Template.Spec.Domain.Firmware = &kubevirtv1.Firmware{Bootloader: originalBootloader}
	vm.UID = types.UID("vm-uid")
	vmi := &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{
		Namespace: testNamespace,
		Name:      testVMName,
		UID:       types.UID("vmi-current"),
	}}
	virtClient := kubevirtfake.NewSimpleClientset(vm, vmi)
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode:             bmcv1.BootOverrideModeOneshot,
		VMUID:            string(vm.UID),
		VMIUID:           string(vmi.UID),
		BootOrders:       map[string]uint{"disk:root": 1},
		OriginalFirmware: bmcv1.FirmwareTypeLegacy,
		OriginalBootloader: &bmcv1.BootloaderBackup{
			BIOS: &bmcv1.BIOSBootloaderBackup{UseSerial: util.Ptr(true)},
		},
	}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	require.NoError(t, vmrm.SetFirmwareMode(context.Background(), FirmwareModeUEFI))
	require.True(t, store.override.FirmwareOverridden)

	require.NoError(t, vmrm.ClearBootOverrides(context.Background()))
	restoredVM, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, originalBootloader, restoredVM.Spec.Template.Spec.Domain.Firmware.Bootloader)
}

func TestVirtualMachineResourceManager_SetFirmwareModeReconcilesConsumedOneshot(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](2)).
		Build()
	vm.UID = types.UID("vm-uid")
	vm.Spec.Template.Spec.Domain.Firmware = &kubevirtv1.Firmware{
		Bootloader: &kubevirtv1.Bootloader{EFI: &kubevirtv1.EFI{}},
	}
	vmi := &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{
		Namespace: testNamespace,
		Name:      testVMName,
		UID:       types.UID("vmi-current"),
	}}
	virtClient := kubevirtfake.NewSimpleClientset(vm, vmi)
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode:               bmcv1.BootOverrideModeOneshot,
		VMUID:              string(vm.UID),
		VMIUID:             "vmi-old",
		BootOrders:         map[string]uint{"disk:root": 1},
		OriginalFirmware:   bmcv1.FirmwareTypeLegacy,
		FirmwareOverridden: true,
		OriginalBootloader: &bmcv1.BootloaderBackup{
			BIOS: &bmcv1.BIOSBootloaderBackup{UseSerial: util.Ptr(true)},
		},
	}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	require.NoError(t, vmrm.SetFirmwareMode(context.Background(), FirmwareModeUEFI))
	require.Nil(t, store.override)
	updatedVM, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](1), updatedVM.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
	require.Nil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.BIOS)
	require.NotNil(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI)

	active, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.False(t, active)
	unchangedVM, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, updatedVM.Spec.Template.Spec.Domain.Firmware.Bootloader,
		unchangedVM.Spec.Template.Spec.Domain.Firmware.Bootloader)
}

func TestBuildFirmwarePatch(t *testing.T) {
	testCases := []struct {
		name     string
		firmware *kubevirtv1.Firmware
		smm      *kubevirtv1.FeatureState
		efi      bool
		expected []map[string]any
	}{
		{
			name:     "nil firmware to EFI",
			firmware: nil,
			efi:      true,
			expected: []map[string]any{
				{
					"op":   "add",
					"path": "/spec/template/spec/domain/firmware",
					"value": map[string]any{
						"bootloader": map[string]any{"efi": map[string]any{"secureBoot": false}},
					},
				},
			},
		},
		{
			name:     "nil firmware to EFI with SMM enabled",
			firmware: nil,
			smm:      &kubevirtv1.FeatureState{},
			efi:      true,
			expected: []map[string]any{
				{
					"op":   "add",
					"path": "/spec/template/spec/domain/firmware",
					"value": map[string]any{
						"bootloader": map[string]any{"efi": map[string]any{"secureBoot": true}},
					},
				},
			},
		},
		{
			name:     "nil firmware to BIOS",
			firmware: nil,
			efi:      false,
			expected: []map[string]any{
				{
					"op":   "add",
					"path": "/spec/template/spec/domain/firmware",
					"value": map[string]any{
						"bootloader": map[string]any{"bios": map[string]any{}},
					},
				},
			},
		},
		{
			name:     "nil bootloader to EFI",
			firmware: &kubevirtv1.Firmware{},
			efi:      true,
			expected: []map[string]any{
				{
					"op":    "add",
					"path":  "/spec/template/spec/domain/firmware/bootloader",
					"value": map[string]any{"efi": map[string]any{"secureBoot": false}},
				},
			},
		},
		{
			name: "already EFI",
			firmware: &kubevirtv1.Firmware{
				Bootloader: &kubevirtv1.Bootloader{EFI: &kubevirtv1.EFI{}},
			},
			efi:      true,
			expected: nil,
		},
		{
			name: "already BIOS",
			firmware: &kubevirtv1.Firmware{
				Bootloader: &kubevirtv1.Bootloader{BIOS: &kubevirtv1.BIOS{}},
			},
			efi:      false,
			expected: nil,
		},
		{
			name: "BIOS to EFI",
			firmware: &kubevirtv1.Firmware{
				Bootloader: &kubevirtv1.Bootloader{BIOS: &kubevirtv1.BIOS{}},
			},
			efi: true,
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/firmware/bootloader/efi", "value": map[string]any{"secureBoot": false}},
				{"op": "remove", "path": "/spec/template/spec/domain/firmware/bootloader/bios"},
			},
		},
		{
			name: "BIOS to EFI with SMM explicitly enabled",
			firmware: &kubevirtv1.Firmware{
				Bootloader: &kubevirtv1.Bootloader{BIOS: &kubevirtv1.BIOS{}},
			},
			smm: &kubevirtv1.FeatureState{Enabled: util.Ptr(true)},
			efi: true,
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/firmware/bootloader/efi", "value": map[string]any{"secureBoot": true}},
				{"op": "remove", "path": "/spec/template/spec/domain/firmware/bootloader/bios"},
			},
		},
		{
			name: "BIOS to EFI with SMM explicitly disabled",
			firmware: &kubevirtv1.Firmware{
				Bootloader: &kubevirtv1.Bootloader{BIOS: &kubevirtv1.BIOS{}},
			},
			smm: &kubevirtv1.FeatureState{Enabled: util.Ptr(false)},
			efi: true,
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/firmware/bootloader/efi", "value": map[string]any{"secureBoot": false}},
				{"op": "remove", "path": "/spec/template/spec/domain/firmware/bootloader/bios"},
			},
		},
		{
			name: "EFI to BIOS",
			firmware: &kubevirtv1.Firmware{
				Bootloader: &kubevirtv1.Bootloader{EFI: &kubevirtv1.EFI{}},
			},
			efi: false,
			expected: []map[string]any{
				{"op": "add", "path": "/spec/template/spec/domain/firmware/bootloader/bios", "value": map[string]any{}},
				{"op": "remove", "path": "/spec/template/spec/domain/firmware/bootloader/efi"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).WithTemplate().Build()
			vm.Spec.Template.Spec.Domain.Firmware = tc.firmware
			if tc.smm != nil {
				vm.Spec.Template.Spec.Domain.Features = &kubevirtv1.Features{SMM: tc.smm}
			}

			require.Equal(t, tc.expected, BuildFirmwarePatch(vm, tc.efi))
		})
	}
}

func TestBuildBootOrderRestorePatch_LeavesAddedDevicesAndClearsConflictingSavedOrder(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](2)).
		WithDisk("new", util.Ptr[uint](1)).
		WithInterface("default", util.Ptr[uint](3)).
		Build()
	backup := &bmcv1.BootOverrideStatus{
		Mode: bmcv1.BootOverrideModeOneshot,
		BootOrders: map[string]uint{
			"disk:root":         1,
			"interface:default": 0,
		},
	}

	require.Equal(t, []map[string]any{
		{"op": "remove", "path": "/spec/template/spec/domain/devices/disks/0/bootOrder"},
		{"op": "remove", "path": "/spec/template/spec/domain/devices/interfaces/0/bootOrder"},
	}, BuildBootOrderRestorePatch(vm, backup))
}

func TestVirtualMachineResourceManager_ClearBootOverrides_WithBackup(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithInterface("default", util.Ptr[uint](1)).
		WithDisk("containerdisk", util.Ptr[uint](2)).
		WithCDRomDisk("cdrom", util.Ptr[uint](3)).
		Build()
	vm.UID = types.UID("vm-current")

	bmc := newTestBMC()
	bmc.Status.BootOverride = &bmcv1.BootOverrideStatus{
		Mode:  bmcv1.BootOverrideModeOneshot,
		VMUID: string(vm.UID),
		BootOrders: map[string]uint{
			"interface:default":  0,
			"disk:containerdisk": 0,
			"cdrom:cdrom":        0,
		},
	}

	fakeBMCClient := newTestBMCClient(bmc)
	fakeVirtClient := kubevirtfake.NewSimpleClientset(vm)

	vmrm := &VirtualMachineResourceManager{
		virtClient: fakeVirtClient,
		store:      NewClusterStateStore(fakeBMCClient, testNamespace, testBMCName),
		namespace:  testNamespace,
		name:       testVMName,
	}

	err := vmrm.ClearBootOverrides(context.Background())
	require.NoError(t, err)

	updatedVM, err := fakeVirtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.TODO(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	for _, d := range updatedVM.Spec.Template.Spec.Domain.Devices.Disks {
		require.Nil(t, d.BootOrder, "disk %s bootOrder should be nil", d.Name)
	}
	for _, iface := range updatedVM.Spec.Template.Spec.Domain.Devices.Interfaces {
		require.Nil(t, iface.BootOrder, "interface %s bootOrder should be nil", iface.Name)
	}
	updatedBMC := &bmcv1.VirtualMachineBMC{}
	err = fakeBMCClient.Get(context.TODO(), client.ObjectKey{Namespace: testNamespace, Name: testBMCName}, updatedBMC)
	require.NoError(t, err)
	require.Nil(t, updatedBMC.Status.BootOverride, "status.bootOverride should be cleared")
}

// TestInitializeReportsVMFirmwareIdentity covers how the SMBIOS system identity
// reported by the BMC (IPMI/Redfish) is derived from the VM's firmware.
func TestInitializeReportsVMFirmwareIdentity(t *testing.T) {
	const vmUID = "0f3a5b7c-2d4e-4f6a-8b9c-0d1e2f3a4b5c"
	const firmwareUUID = "5d307ca9-b3ef-428c-8861-06e72d69f223"
	const firmwareSerial = "e4686d2c-6e8d-4335-b8fd-81bee22f4815"

	tests := []struct {
		name       string
		firmware   *kubevirtv1.Firmware
		wantUUID   string
		wantSerial string
	}{
		{
			name:       "mirrors the VM firmware",
			firmware:   &kubevirtv1.Firmware{UUID: types.UID(firmwareUUID), Serial: firmwareSerial},
			wantUUID:   firmwareUUID,
			wantSerial: firmwareSerial,
		},
		{
			name:       "falls back to KubeVirt's legacy UUID and the VM UID",
			firmware:   nil,
			wantUUID:   util.LegacyFirmwareUUID(testVMName),
			wantSerial: vmUID,
		},
		{
			name:       "reports the null UUID for an unusable firmware.uuid",
			firmware:   &kubevirtv1.Firmware{UUID: "not-a-uuid", Serial: firmwareSerial},
			wantUUID:   util.ZeroSystemUUID,
			wantSerial: firmwareSerial,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vm := &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testVMName, UID: types.UID(vmUID)},
				Spec: kubevirtv1.VirtualMachineSpec{
					Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{},
				},
			}
			if tt.firmware != nil {
				vm.Spec.Template.Spec.Domain.Firmware = tt.firmware
			}

			rm := NewVirtualMachineResourceManager(
				kubevirtfake.NewSimpleClientset(vm),
				cdifake.NewSimpleClientset(),
				NewClusterStateStore(newTestBMCClient(newTestBMC()), testNamespace, testBMCName),
				newTestBMCClient(newTestBMC()),
				NewStaticVirtualMediaConfigSource(VirtualMediaConfig{}),
				"3b7bbc8b559d8a712e502afd9d1cb9251aacb2f3",
			)
			require.NoError(t, rm.Initialize(context.Background(), testNamespace, testVMName))

			gotUUID, err := rm.GetSystemUUID(context.Background())
			require.NoError(t, err)
			require.Equal(t, tt.wantUUID, gotUUID)

			gotSerial, err := rm.GetSystemSerial(context.Background())
			require.NoError(t, err)
			require.Equal(t, tt.wantSerial, gotSerial)

			generated := rm.computerSystem.(*ComputerSystemAdapter).ComputerSystem()
			require.Equal(t, util.SystemName(testNamespace, testVMName), generated.Name)
			require.Equal(t, tt.wantUUID, generated.UUID)
			require.NotNil(t, generated.SerialNumber)
			require.Equal(t, tt.wantSerial, *generated.SerialNumber)
		})
	}
}

func TestVirtualMachineResourceManager_ClearBootOverridesDoesNotRestoreIntoReplacementVM(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](7)).
		Build()
	vm.UID = types.UID("vm-new")
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMUID:      "vm-deleted",
		VMIUID:     "vmi-old",
		BootOrders: map[string]uint{"disk:root": 1},
	}}
	virtClient := kubevirtfake.NewSimpleClientset(vm)
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	require.NoError(t, vmrm.ClearBootOverrides(context.Background()))
	require.Nil(t, store.override)

	current, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](7), current.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
}

func TestVirtualMachineResourceManager_ClearBootOverridesRestoresLegacyOneshot(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](7)).
		Build()
	vm.UID = types.UID("vm-current")
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMIUID:     "vmi-old",
		BootOrders: map[string]uint{"disk:root": 1},
	}}
	virtClient := kubevirtfake.NewSimpleClientset(vm)
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	require.NoError(t, vmrm.ClearBootOverrides(context.Background()))
	require.Nil(t, store.override)

	current, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](1), current.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
}

func TestVirtualMachineResourceManager_ReconcileBootOverrideClearsStateWhenVMDeleted(t *testing.T) {
	store := NewClusterStateStore(newTestBMCClient(newTestBMC()), testNamespace, testBMCName)
	require.NoError(t, store.SaveBootOverride(context.Background(), &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMIUID:     "uid-old",
		BootOrders: map[string]uint{"disk:root": 1},
	}))

	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(),
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	pending, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.False(t, pending)

	override, err := store.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Nil(t, override)
}

func TestVirtualMachineResourceManager_NewOneshotDuringRestoreWindowTargetsNextVMI(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](2)).
		WithCDRomDisk("cdrom", util.Ptr[uint](3)).
		WithInterface("default", util.Ptr[uint](1)).
		Build()
	vm.UID = types.UID("vm-uid")
	currentVMI := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      testVMName,
			UID:       types.UID("uid-current"),
		},
	}
	virtClient := kubevirtfake.NewSimpleClientset(vm, currentVMI)

	store := NewClusterStateStore(newTestBMCClient(newTestBMC()), testNamespace, testBMCName)
	require.NoError(t, store.SaveBootOverride(context.Background(), &bmcv1.BootOverrideStatus{
		Mode:             bmcv1.BootOverrideModeOneshot,
		VMUID:            "vm-uid",
		VMIUID:           "uid-previous",
		OriginalFirmware: bmcv1.FirmwareTypeLegacy,
		BootOrders: map[string]uint{
			"disk:root":         1,
			"cdrom:cdrom":       3,
			"interface:default": 2,
		},
	}))

	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	// The previous oneshot booted as uid-current, but the polling restore has
	// not run yet. This request must become the override for the next VMI.
	require.NoError(t, vmrm.SetBootDevice(context.Background(), BootDeviceCd, &BootOptions{Mode: BootModeOneshot}))

	override, err := store.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Equal(t, "vm-uid", override.VMUID)
	require.Equal(t, "uid-current", override.VMIUID)
	require.Equal(t, map[string]uint{
		"disk:root":         1,
		"cdrom:cdrom":       3,
		"interface:default": 2,
	}, override.BootOrders, "the original backup must survive across consecutive oneshots")

	pending, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.True(t, pending, "the new oneshot must wait for a newer VMI")

	require.NoError(t, virtClient.KubevirtV1().VirtualMachineInstances(testNamespace).
		Delete(context.Background(), testVMName, metav1.DeleteOptions{}))
	_, err = virtClient.KubevirtV1().VirtualMachineInstances(testNamespace).
		Create(context.Background(), &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testNamespace,
				Name:      testVMName,
				UID:       types.UID("uid-next"),
			},
		}, metav1.CreateOptions{})
	require.NoError(t, err)

	pending, err = vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.False(t, pending)

	restoredVM, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](1), restoredVM.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
	require.Equal(t, util.Ptr[uint](3), restoredVM.Spec.Template.Spec.Domain.Devices.Disks[1].BootOrder)
	require.Equal(t, util.Ptr[uint](2), restoredVM.Spec.Template.Spec.Domain.Devices.Interfaces[0].BootOrder)

	override, err = store.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Nil(t, override)
}

func TestVirtualMachineResourceManager_ReconcileBootOverrideDoesNotRestoreIntoRecreatedVM(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](7)).
		Build()
	vm.UID = types.UID("vm-new")
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      testVMName,
			UID:       types.UID("vmi-new"),
		},
	}
	virtClient := kubevirtfake.NewSimpleClientset(vm, vmi)

	store := NewClusterStateStore(newTestBMCClient(newTestBMC()), testNamespace, testBMCName)
	require.NoError(t, store.SaveBootOverride(context.Background(), &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMUID:      "vm-deleted",
		VMIUID:     "vmi-old",
		BootOrders: map[string]uint{"disk:root": 1},
	}))

	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	pending, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.False(t, pending)

	currentVM, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](7), currentVM.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)

	override, err := store.GetBootOverride(context.Background())
	require.NoError(t, err)
	require.Nil(t, override)
}

func TestVirtualMachineResourceManager_ReconcileBootOverrideAdoptsLegacyOneshotWhileOffline(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](7)).
		Build()
	vm.UID = types.UID("vm-current")
	virtClient := kubevirtfake.NewSimpleClientset(vm)
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMIUID:     "vmi-old",
		BootOrders: map[string]uint{"disk:root": 1},
	}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: virtClient,
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	active, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, string(vm.UID), store.override.VMUID)

	current, err := virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](7), current.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
}

func TestVirtualMachineResourceManager_ReconcileBootOverrideAdoptsAndRestoresConsumedLegacyOneshot(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](7)).
		Build()
	vm.UID = types.UID("vm-current")
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      testVMName,
			UID:       types.UID("vmi-next"),
		},
	}
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMIUID:     "vmi-old",
		BootOrders: map[string]uint{"disk:root": 1},
	}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	active, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.False(t, active)
	require.Nil(t, store.override)
	require.NotEmpty(t, store.saved)
	require.Equal(t, string(vm.UID), store.saved[0].VMUID)
	require.Equal(t, bmcv1.BootOverrideModeOneshot, store.saved[0].Mode)

	current, err := vmrm.virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](1), current.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
}

func TestVirtualMachineResourceManager_ReconcileBootOverrideClearsLegacyPersistentMarkerWithoutVM(t *testing.T) {
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode: bmcv1.BootOverrideModePersistent,
	}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(),
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	active, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.False(t, active)
	require.Nil(t, store.override)
}

func TestVirtualMachineResourceManager_ReconcileBootOverrideAdoptsLegacyPersistentMarker(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](1)).
		Build()
	vm.UID = types.UID("vm-current")
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode: bmcv1.BootOverrideModePersistent,
	}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm),
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	active, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, string(vm.UID), store.override.VMUID)
	require.Equal(t, bmcv1.BootOverrideModePersistent, store.override.Mode)
}

func TestVirtualMachineResourceManager_ReconcileBootOverrideMigratesVerifiableLegacyState(t *testing.T) {
	vm := builder.NewVirtualMachineBuilder(testNamespace, testVMName).
		WithDisk("root", util.Ptr[uint](2)).
		Build()
	vm.UID = types.UID("vm-current")
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      testVMName,
			UID:       types.UID("vmi-current"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: kubevirtv1.SchemeGroupVersion.String(),
				Kind:       "VirtualMachine",
				Name:       testVMName,
				UID:        vm.UID,
				Controller: util.Ptr(true),
			}},
		},
	}
	store := &failingStateStore{override: &bmcv1.BootOverrideStatus{
		Mode:       bmcv1.BootOverrideModeOneshot,
		VMIUID:     string(vmi.UID),
		BootOrders: map[string]uint{"disk:root": 1},
	}}
	vmrm := &VirtualMachineResourceManager{
		virtClient: kubevirtfake.NewSimpleClientset(vm, vmi),
		store:      store,
		namespace:  testNamespace,
		name:       testVMName,
	}

	active, err := vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, string(vm.UID), store.override.VMUID)

	virtClient := vmrm.virtClient.KubevirtV1().VirtualMachineInstances(testNamespace)
	require.NoError(t, virtClient.Delete(context.Background(), testVMName, metav1.DeleteOptions{}))
	nextVMI := vmi.DeepCopy()
	nextVMI.UID = types.UID("vmi-next")
	_, err = virtClient.Create(context.Background(), nextVMI, metav1.CreateOptions{})
	require.NoError(t, err)

	active, err = vmrm.ReconcileBootOverride(context.Background())
	require.NoError(t, err)
	require.False(t, active)
	require.Nil(t, store.override)
	current, err := vmrm.virtClient.KubevirtV1().VirtualMachines(testNamespace).
		Get(context.Background(), testVMName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, util.Ptr[uint](1), current.Spec.Template.Spec.Domain.Devices.Disks[0].BootOrder)
}
