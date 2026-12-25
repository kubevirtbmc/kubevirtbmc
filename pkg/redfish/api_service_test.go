package redfish

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/resourcemanager"
)

// TestComputerSystemResetPostUnsupportedResetType covers ResetType values
// that are valid in the Redfish ResetType enum but not in the
// ResetType@Redfish.AllowableValues this service advertises. They are a
// client error (400), not a service failure (500), and must not reach the
// ResourceManager.
func TestComputerSystemResetPostUnsupportedResetType(t *testing.T) {
	unsupported := []server.ResourceResetType{
		server.RESOURCERESETTYPE_FORCE_ON,
		server.RESOURCERESETTYPE_POWER_CYCLE,
		server.RESOURCERESETTYPE_PUSH_POWER_BUTTON,
		server.RESOURCERESETTYPE_NMI,
		server.RESOURCERESETTYPE_SUSPEND,
	}

	for _, resetType := range unsupported {
		t.Run(string(resetType), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockRM := resourcemanager.NewMockResourceManager(ctrl) // no calls expected
			svc := NewAPIService(testUsername, testPassword, mockRM)

			resp, err := svc.RedfishV1SystemsComputerSystemIdActionsComputerSystemResetPost(
				context.Background(), "1", server.ComputerSystemV1220ResetRequestBody{ResetType: resetType})
			require.NoError(t, err)
			assert.Equal(t, http.StatusBadRequest, resp.Code)

			body, ok := resp.Body.(server.RedfishError)
			require.True(t, ok, "body should be a RedfishError, got %T", resp.Body)
			require.Len(t, body.Error.MessageExtendedInfo, 1)
			assert.Equal(t, "Base.1.10.ActionParameterValueNotInList", body.Error.MessageExtendedInfo[0].MessageId)
			assert.Contains(t, body.Error.MessageExtendedInfo[0].Message, string(resetType))
		})
	}
}

func TestComputerSystemResetPostPauseResume(t *testing.T) {
	for _, resetType := range []server.ResourceResetType{
		server.RESOURCERESETTYPE_PAUSE,
		server.RESOURCERESETTYPE_RESUME,
	} {
		t.Run(string(resetType), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockRM := resourcemanager.NewMockResourceManager(ctrl)
			if resetType == server.RESOURCERESETTYPE_PAUSE {
				mockRM.EXPECT().Pause(gomock.Any()).Return(nil)
			} else {
				mockRM.EXPECT().Resume(gomock.Any()).Return(nil)
			}
			svc := NewAPIService(testUsername, testPassword, mockRM)

			resp, err := svc.RedfishV1SystemsComputerSystemIdActionsComputerSystemResetPost(
				context.Background(), "1", server.ComputerSystemV1220ResetRequestBody{ResetType: resetType})
			require.NoError(t, err)
			assert.Equal(t, http.StatusNoContent, resp.Code)
		})
	}
}

func TestComputerSystemResetPostPauseRejected(t *testing.T) {
	testCases := []struct {
		name          string
		err           error
		wantCode      int
		wantMessageId string
	}{
		{"not running", resourcemanager.ErrNotRunning, http.StatusConflict, "Base.1.2.GeneralError"},
		{"unsupported liveness probe", resourcemanager.ErrPauseUnsupported, http.StatusBadRequest, "Base.1.10.ActionParameterValueNotInList"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockRM := resourcemanager.NewMockResourceManager(ctrl)
			mockRM.EXPECT().Pause(gomock.Any()).Return(fmt.Errorf("pause failed: %w", tc.err))
			svc := NewAPIService(testUsername, testPassword, mockRM)

			resp, err := svc.RedfishV1SystemsComputerSystemIdActionsComputerSystemResetPost(
				context.Background(), "1", server.ComputerSystemV1220ResetRequestBody{ResetType: server.RESOURCERESETTYPE_PAUSE})
			require.NoError(t, err)
			assert.Equal(t, tc.wantCode, resp.Code)
			body, ok := resp.Body.(server.RedfishError)
			require.True(t, ok)
			require.Len(t, body.Error.MessageExtendedInfo, 1)
			assert.Equal(t, tc.wantMessageId, body.Error.MessageExtendedInfo[0].MessageId)
		})
	}
}

func TestComputerSystemGetAdvertisesPauseResume(t *testing.T) {
	for _, pauseUnsupported := range []bool{false, true} {
		t.Run(fmt.Sprintf("pauseUnsupported=%t", pauseUnsupported), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockRM := resourcemanager.NewMockResourceManager(ctrl)
			system := resourcemanager.NewComputerSystem("1", "default/test-vm", "", "", server.RESOURCEPOWERSTATE_ON)
			system.SetPauseUnsupported(pauseUnsupported)
			mockRM.EXPECT().GetComputerSystem(gomock.Any()).Return(system, nil)
			mockRM.EXPECT().GetBootFlags(gomock.Any()).Return(&resourcemanager.BootFlagsState{}, nil)
			svc := NewAPIService(testUsername, testPassword, mockRM)

			resp, err := svc.RedfishV1SystemsComputerSystemIdGet(context.Background(), "1")
			require.NoError(t, err)
			body, err := json.Marshal(resp.Body)
			require.NoError(t, err)
			assert.Contains(t, string(body), `"Resume"`)
			assert.Equal(t, !pauseUnsupported, strings.Contains(string(body), `"Pause"`))
		})
	}
}

// TestComputerSystemResetPostSupportedResetTypeError checks that a real
// ResourceManager failure on a supported ResetType still maps to 500.
func TestComputerSystemResetPostSupportedResetTypeError(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	mockRM.EXPECT().PowerOn(gomock.Any()).Return(assert.AnError)
	svc := NewAPIService(testUsername, testPassword, mockRM)

	resp, err := svc.RedfishV1SystemsComputerSystemIdActionsComputerSystemResetPost(
		context.Background(), "1", server.ComputerSystemV1220ResetRequestBody{ResetType: server.RESOURCERESETTYPE_ON})
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.Code)
}

func TestOperatingSystemGetUsesResourceManager(t *testing.T) {
	ctrl := gomock.NewController(t)
	expected := &server.OperatingSystemV101OperatingSystem{
		OdataId:   "/redfish/v1/Systems/1/OperatingSystem",
		OdataType: "#OperatingSystem.v1_0_1.OperatingSystem",
		Id:        "1",
		Name:      "Fedora Linux 41",
	}
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	mockRM.EXPECT().GetOperatingSystem(gomock.Any()).Return(expected, nil)
	svc := NewAPIService(testUsername, testPassword, mockRM)

	resp, err := svc.RedfishV1SystemsComputerSystemIdOperatingSystemGet(context.Background(), "1")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.Code)
	assert.Same(t, expected, resp.Body)
}

func TestOperatingSystemGetPropagatesError(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	mockRM.EXPECT().GetOperatingSystem(gomock.Any()).Return(nil, assert.AnError)
	svc := NewAPIService(testUsername, testPassword, mockRM)

	resp, err := svc.RedfishV1SystemsComputerSystemIdOperatingSystemGet(context.Background(), "1")
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.Code)
	body, ok := resp.Body.(server.RedfishError)
	require.True(t, ok)
	require.Len(t, body.Error.MessageExtendedInfo, 1)
	assert.Equal(t, "Base.1.2.GeneralError", body.Error.MessageExtendedInfo[0].MessageId)
	assert.Equal(t, "Base.1.2.GeneralError", body.Error.Code)
	assert.Equal(t, "A general error has occurred. See ExtendedInfo for more information.", body.Error.Message)
	assert.Equal(t, assert.AnError.Error(), body.Error.MessageExtendedInfo[0].Message)
}

func TestSimpleStorageCollection(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	svc := NewAPIService(testUsername, testPassword, mockRM)

	resp, err := svc.RedfishV1SystemsComputerSystemIdSimpleStorageGet(context.Background(), "1")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.Code)
	body, ok := resp.Body.(*server.SimpleStorageCollectionSimpleStorageCollection)
	require.True(t, ok)
	assert.Equal(t, "/redfish/v1/Systems/1/SimpleStorage", body.OdataId)
	assert.Equal(t, "#SimpleStorageCollection.SimpleStorageCollection", body.OdataType)
	assert.Equal(t, "Simple Storage Collection", body.Name)
	assert.Equal(t, int64(1), body.MembersodataCount)
	assert.Equal(t, []server.OdataV4IdRef{{OdataId: "/redfish/v1/Systems/1/SimpleStorage/1"}}, body.Members)
}

func TestSimpleStorageGetUsesResourceManager(t *testing.T) {
	ctrl := gomock.NewController(t)
	capacity := int64(10737418240)
	expected := &server.SimpleStorageV131SimpleStorage{
		OdataId:   "/redfish/v1/Systems/1/SimpleStorage/1",
		OdataType: "#SimpleStorage.v1_3_1.SimpleStorage",
		Id:        "1",
		Name:      "Simple Storage",
		Devices: []server.SimpleStorageV131Device{{
			Name:          "rootdisk",
			CapacityBytes: &capacity,
			Status:        server.ResourceStatus{State: server.RESOURCESTATE_ENABLED},
		}},
	}
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	mockRM.EXPECT().GetSimpleStorage(gomock.Any()).Return(expected, nil)
	svc := NewAPIService(testUsername, testPassword, mockRM)

	resp, err := svc.RedfishV1SystemsComputerSystemIdSimpleStorageSimpleStorageIdGet(context.Background(), "1", "1")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.Code)

	data, err := json.Marshal(resp.Body)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(data, &body))
	assert.NotContains(t, body, "Links")
	assert.Equal(t, "/redfish/v1/Systems/1/SimpleStorage/1", body["@odata.id"])
	assert.Equal(t, "#SimpleStorage.v1_3_1.SimpleStorage", body["@odata.type"])
	devices, ok := body["Devices"].([]any)
	require.True(t, ok)
	require.Len(t, devices, 1)
	device, ok := devices[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "rootdisk", device["Name"])
	assert.Equal(t, float64(10737418240), device["CapacityBytes"])
	status, ok := device["Status"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "Enabled", status["State"])
}

func TestSimpleStorageGetPropagatesError(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	mockRM.EXPECT().GetSimpleStorage(gomock.Any()).Return(nil, assert.AnError)
	svc := NewAPIService(testUsername, testPassword, mockRM)

	resp, err := svc.RedfishV1SystemsComputerSystemIdSimpleStorageSimpleStorageIdGet(context.Background(), "1", "1")
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.Code)
	body, ok := resp.Body.(server.RedfishError)
	require.True(t, ok)
	require.Len(t, body.Error.MessageExtendedInfo, 1)
	assert.Equal(t, "Base.1.2.GeneralError", body.Error.MessageExtendedInfo[0].MessageId)
	assert.Equal(t, "Base.1.2.GeneralError", body.Error.Code)
	assert.Equal(t, "A general error has occurred. See ExtendedInfo for more information.", body.Error.Message)
	assert.Equal(t, assert.AnError.Error(), body.Error.MessageExtendedInfo[0].Message)
}

func TestSimpleStorageGetRejectsUnknownID(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	svc := NewAPIService(testUsername, testPassword, mockRM)

	resp, err := svc.RedfishV1SystemsComputerSystemIdSimpleStorageSimpleStorageIdGet(context.Background(), "1", "999")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.Code)
	body, ok := resp.Body.(server.RedfishError)
	require.True(t, ok)
	require.Len(t, body.Error.MessageExtendedInfo, 1)
	assert.Equal(t, "Base.1.2.GeneralError", body.Error.MessageExtendedInfo[0].MessageId)
	assert.Equal(t, "Base.1.2.GeneralError", body.Error.Code)
	assert.Equal(t, "A general error has occurred. See ExtendedInfo for more information.", body.Error.Message)
	assert.Contains(t, body.Error.MessageExtendedInfo[0].Message, "999")
}

// TestComputerSystemPatchUnsupportedBootTarget checks that an unsupported
// target is a client error (400) and never reaches a ResourceManager setter.
func TestComputerSystemPatchUnsupportedBootTarget(t *testing.T) {
	for _, target := range []server.ComputerSystemBootSource{
		server.COMPUTERSYSTEMBOOTSOURCE_NONE,
		"INVALID_TARGET",
	} {
		t.Run(string(target), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockRM := resourcemanager.NewMockResourceManager(ctrl) // no calls expected
			svc := NewAPIService(testUsername, testPassword, mockRM)

			resp, err := svc.RedfishV1SystemsComputerSystemIdPatch(
				context.Background(), "1", server.ComputerSystemV1220ComputerSystem{
					Boot: server.ComputerSystemV1220Boot{
						BootSourceOverrideTarget:  target,
						BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_ONCE,
						BootSourceOverrideMode:    server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
					},
				})
			require.NoError(t, err)
			assert.Equal(t, http.StatusBadRequest, resp.Code)

			body, ok := resp.Body.(server.RedfishError)
			require.True(t, ok, "body should be a RedfishError, got %T", resp.Body)
			require.Len(t, body.Error.MessageExtendedInfo, 1)
			assert.Equal(t, "Base.1.2.PropertyValueNotInList", body.Error.MessageExtendedInfo[0].MessageId)
			assert.Contains(t, body.Error.MessageExtendedInfo[0].Message, string(target))
		})
	}
}
