package redfish

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	bmcv1 "kubevirt.io/kubevirtbmc/api/bmc/v1beta1"
	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/resourcemanager"
	"kubevirt.io/kubevirtbmc/pkg/util"
)

func expectUpdateBootOverride(
	mockRM *resourcemanager.MockResourceManager,
	mode resourcemanager.BootMode,
	efiBoot *bool,
	returnErr error,
) {
	mockRM.EXPECT().
		UpdateBootOverride(gomock.Any(), &resourcemanager.BootOptions{Mode: mode, EFIBoot: efiBoot}).
		Return(returnErr)
}

func TestPatchComputerSystemOmittedTarget(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	handler := NewHandler(testUsername, testPassword, mockRM)

	testCases := []struct {
		name        string
		boot        server.ComputerSystemV1220Boot
		mockSetup   func()
		expectError bool
	}{
		{
			name: "mode only under active oneshot override",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideMode: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {
				mockRM.EXPECT().GetBootOverride(gomock.Any()).Return(&bmcv1.BootOverrideStatus{
					Mode: bmcv1.BootOverrideModeOneshot,
				}, nil)
				expectSetFirmwareMode(mockRM, resourcemanager.FirmwareModeUEFI, nil)
			},
			expectError: false,
		},
		{
			name: "continuous with mode and no target keeps the current target",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_CONTINUOUS,
				BootSourceOverrideMode:    server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {
				expectUpdateBootOverride(mockRM, resourcemanager.BootModePersistent, util.Ptr(true), nil)
			},
			expectError: false,
		},
		{
			name: "once with mode and no target keeps the current target",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_ONCE,
				BootSourceOverrideMode:    server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {
				expectUpdateBootOverride(mockRM, resourcemanager.BootModeOneshot, util.Ptr(true), nil)
			},
			expectError: false,
		},
		{
			name: "continuous only updates the duration",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_CONTINUOUS,
			},
			mockSetup: func() {
				expectUpdateBootOverride(mockRM, resourcemanager.BootModePersistent, nil, nil)
			},
			expectError: false,
		},
		{
			name: "once only updates the duration",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_ONCE,
			},
			mockSetup: func() {
				expectUpdateBootOverride(mockRM, resourcemanager.BootModeOneshot, nil, nil)
			},
			expectError: false,
		},
		{
			name: "once with mode returns the update error",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_ONCE,
				BootSourceOverrideMode:    server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {
				expectUpdateBootOverride(mockRM, resourcemanager.BootModeOneshot, util.Ptr(true), assert.AnError)
			},
			expectError: true,
		},
		{
			name: "disabled with mode clears the override before setting firmware",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_DISABLED,
				BootSourceOverrideMode:    server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {
				clearCall := mockRM.EXPECT().ClearBootOverrides(gomock.Any()).Return(nil)
				mockRM.EXPECT().SetFirmwareMode(gomock.Any(), resourcemanager.FirmwareModeUEFI).Return(nil).After(clearCall)
			},
			expectError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.mockSetup()
			err := handler.PatchComputerSystem(context.Background(), &server.ComputerSystemV1220ComputerSystem{Boot: tc.boot})
			if tc.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPatchComputerSystemUnsupportedTarget(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRM := resourcemanager.NewMockResourceManager(ctrl)
	handler := NewHandler(testUsername, testPassword, mockRM)

	testCases := []struct {
		name      string
		boot      server.ComputerSystemV1220Boot
		mockSetup func()
	}{
		{
			name: "unsupported target with explicit duration and mode changes nothing",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideTarget:  server.COMPUTERSYSTEMBOOTSOURCE_NONE,
				BootSourceOverrideEnabled: server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEENABLED_ONCE,
				BootSourceOverrideMode:    server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {},
		},
		{
			name: "unsupported target with mode under active override changes nothing",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideTarget: server.COMPUTERSYSTEMBOOTSOURCE_NONE,
				BootSourceOverrideMode:   server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {
				mockRM.EXPECT().GetBootOverride(gomock.Any()).Return(&bmcv1.BootOverrideStatus{
					Mode: bmcv1.BootOverrideModeOneshot,
				}, nil)
			},
		},
		{
			name: "unsupported target with mode and no override changes nothing",
			boot: server.ComputerSystemV1220Boot{
				BootSourceOverrideTarget: server.COMPUTERSYSTEMBOOTSOURCE_NONE,
				BootSourceOverrideMode:   server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
			},
			mockSetup: func() {
				mockRM.EXPECT().GetBootOverride(gomock.Any()).Return(nil, nil)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.mockSetup()
			err := handler.PatchComputerSystem(context.Background(), &server.ComputerSystemV1220ComputerSystem{Boot: tc.boot})
			assert.ErrorIs(t, err, errUnsupportedBootTarget)
		})
	}
}
