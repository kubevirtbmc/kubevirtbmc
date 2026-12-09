package virtbmcagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/gomega"
	"k8s.io/client-go/rest"
	testutil "kubevirt.io/kubevirtbmc/test/util"
)

type computerSystemResponse struct {
	PowerState       string `json:"PowerState"`
	ProcessorSummary struct {
		Count                 *int64 `json:"Count"`
		CoreCount             *int64 `json:"CoreCount"`
		LogicalProcessorCount *int64 `json:"LogicalProcessorCount"`
	} `json:"ProcessorSummary"`
	MemorySummary struct {
		TotalSystemMemoryGiB *float32 `json:"TotalSystemMemoryGiB"`
	} `json:"MemorySummary"`
}

type operatingSystemResponse struct {
	Name   string `json:"Name"`
	Kernel struct {
		Release *string `json:"Release"`
		Version *string `json:"Version"`
		Machine *string `json:"Machine"`
	} `json:"Kernel"`
}

type simpleStorageCollectionResponse struct {
	Members []struct {
		OdataId string `json:"@odata.id"`
	} `json:"Members"`
	MembersodataCount int64 `json:"Members@odata.count"`
}

type simpleStorageDevice struct {
	Name          string `json:"Name"`
	CapacityBytes *int64 `json:"CapacityBytes"`
	Status        struct {
		State string `json:"State"`
	} `json:"Status"`
}

type simpleStorageResponse struct {
	Devices []simpleStorageDevice `json:"Devices"`
}

func getRedfishJSON(ctx context.Context, cfg *rest.Config, namespace string, req RedfishRequest, target any) error {
	out, err := testutil.RunCurlRedfish(ctx, cfg, namespace, req)
	if err != nil {
		return err
	}
	start := strings.Index(out, "{")
	if start < 0 {
		return fmt.Errorf("Redfish response has no JSON object: %q", out)
	}
	if err := json.Unmarshal([]byte(out[start:]), target); err != nil {
		return fmt.Errorf("decode Redfish response: %w", err)
	}
	return nil
}

func expectRedfishPowerState(ctx context.Context, cfg *rest.Config, namespace string, req RedfishRequest, want string) {
	EventuallyWithOffset(1, func(g Gomega) {
		var system computerSystemResponse
		g.Expect(getRedfishJSON(ctx, cfg, namespace, req, &system)).To(Succeed())
		g.Expect(system.PowerState).To(Equal(want))
	}, agentTestTimeout, agentTestInterval).Should(Succeed())
}

func expectIPMIPowerState(ctx context.Context, cfg *rest.Config, namespace string, req IPMIRequest, want string) {
	EventuallyWithOffset(1, func(g Gomega) {
		out, _, err := testutil.RunIPMIInCluster(ctx, cfg, namespace, req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(ContainSubstring("Chassis Power is " + want))
	}, agentTestTimeout, agentTestInterval).Should(Succeed())
}

func findSimpleStorageDevice(devices []simpleStorageDevice, name string) *simpleStorageDevice {
	for i := range devices {
		if devices[i].Name == name {
			return &devices[i]
		}
	}
	return nil
}

func expectOptionalString(g Gomega, actual *string, expected string) {
	if expected == "" {
		g.Expect(actual).To(BeNil())
		return
	}
	g.Expect(actual).NotTo(BeNil())
	g.Expect(*actual).To(Equal(expected))
}
