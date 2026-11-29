//go:build (windows || (linux && cgo)) && (amd64 || arm64)

package levelzero

import (
	"errors"
	"strings"
	"testing"
	"unsafe"
)

// The sizes and offsets of the C types each Go struct stands for, from
// ze_api.h v1.21-r1.21.26 (oneapi-src/level-zero, include/ze_api.h) and
// ze_graph_ext.h 1.21 (intel/level-zero-npu-extensions) compiled with
// sizeof and offsetof on LP64; Windows' LLP64 lays them out the same,
// since none has a long. A Go struct shorter than its C type would let the
// driver write past it.
func TestStructsMatchLevelZeroHeaders(t *testing.T) {
	type field struct {
		name      string
		got, want uintptr
	}
	var (
		idt zeInitDriverTypeDesc
		dp  zeDriverProperties
		ext zeDriverExtProps
		dev zeDeviceProperties
		ctx zeContextDesc
		qg  zeCommandQueueGroupProperties
		qd  zeCommandQueueDesc
		ld  zeCommandListDesc
		hm  zeHostMemAllocDesc
		dgp zeDeviceGraphProperties
		gd  zeGraphDesc
		gp  zeGraphProperties
		ap  zeGraphArgumentProperties
		ddi zeGraphDDI
	)
	for _, f := range []field{
		{"ze_init_driver_type_desc_t", unsafe.Sizeof(idt), 24},
		{"ze_init_driver_type_desc_t.pNext", unsafe.Offsetof(idt.pNext), 8},
		{"ze_init_driver_type_desc_t.flags", unsafe.Offsetof(idt.flags), 16},
		{"ze_driver_properties_t", unsafe.Sizeof(dp), 40},
		{"ze_driver_properties_t.uuid", unsafe.Offsetof(dp.uuid), 16},
		{"ze_driver_properties_t.driverVersion", unsafe.Offsetof(dp.driverVersion), 32},
		{"ze_driver_extension_properties_t", unsafe.Sizeof(ext), 260},
		{"ze_driver_extension_properties_t.version", unsafe.Offsetof(ext.version), 256},
		{"ze_device_properties_t", unsafe.Sizeof(dev), 368},
		{"ze_device_properties_t.type", unsafe.Offsetof(dev.dtype), 16},
		{"ze_device_properties_t.deviceId", unsafe.Offsetof(dev.deviceID), 24},
		{"ze_device_properties_t.maxMemAllocSize", unsafe.Offsetof(dev.maxMemAllocSize), 40},
		{"ze_device_properties_t.timerResolution", unsafe.Offsetof(dev.timerResolution), 80},
		{"ze_device_properties_t.uuid", unsafe.Offsetof(dev.uuid), 96},
		{"ze_device_properties_t.name", unsafe.Offsetof(dev.name), 112},
		{"ze_context_desc_t", unsafe.Sizeof(ctx), 24},
		{"ze_context_desc_t.flags", unsafe.Offsetof(ctx.flags), 16},
		{"ze_command_queue_group_properties_t", unsafe.Sizeof(qg), 40},
		{"ze_command_queue_group_properties_t.flags", unsafe.Offsetof(qg.flags), 16},
		{"ze_command_queue_group_properties_t.maxMemoryFillPatternSize", unsafe.Offsetof(qg.maxMemoryFillPatternSize), 24},
		{"ze_command_queue_group_properties_t.numQueues", unsafe.Offsetof(qg.numQueues), 32},
		{"ze_command_queue_desc_t", unsafe.Sizeof(qd), 40},
		{"ze_command_queue_desc_t.ordinal", unsafe.Offsetof(qd.ordinal), 16},
		{"ze_command_queue_desc_t.index", unsafe.Offsetof(qd.index), 20},
		{"ze_command_queue_desc_t.flags", unsafe.Offsetof(qd.flags), 24},
		{"ze_command_queue_desc_t.mode", unsafe.Offsetof(qd.mode), 28},
		{"ze_command_queue_desc_t.priority", unsafe.Offsetof(qd.priority), 32},
		{"ze_command_list_desc_t", unsafe.Sizeof(ld), 24},
		{"ze_command_list_desc_t.commandQueueGroupOrdinal", unsafe.Offsetof(ld.ordinal), 16},
		{"ze_command_list_desc_t.flags", unsafe.Offsetof(ld.flags), 20},
		{"ze_host_mem_alloc_desc_t", unsafe.Sizeof(hm), 24},
		{"ze_host_mem_alloc_desc_t.flags", unsafe.Offsetof(hm.flags), 16},
		{"ze_device_graph_properties_t", unsafe.Sizeof(dgp), 32},
		{"ze_device_graph_properties_t.graphExtensionVersion", unsafe.Offsetof(dgp.graphExtensionVersion), 16},
		{"ze_device_graph_properties_t.compilerVersion", unsafe.Offsetof(dgp.compilerMajor), 20},
		{"ze_device_graph_properties_t.graphFormatsSupported", unsafe.Offsetof(dgp.graphFormatsSupported), 24},
		{"ze_device_graph_properties_t.maxOVOpsetVersionSupported", unsafe.Offsetof(dgp.maxOVOpsetVersionSupported), 28},
		{"ze_graph_desc_t", unsafe.Sizeof(gd), 48},
		{"ze_graph_desc_t.format", unsafe.Offsetof(gd.format), 16},
		{"ze_graph_desc_t.inputSize", unsafe.Offsetof(gd.inputSize), 24},
		{"ze_graph_desc_t.pInput", unsafe.Offsetof(gd.pInput), 32},
		{"ze_graph_desc_t.pBuildFlags", unsafe.Offsetof(gd.pBuildFlags), 40},
		{"ze_graph_properties_t", unsafe.Sizeof(gp), 24},
		{"ze_graph_properties_t.numGraphArgs", unsafe.Offsetof(gp.numGraphArgs), 16},
		{"ze_graph_argument_properties_t", unsafe.Sizeof(ap), 312},
		{"ze_graph_argument_properties_t.name", unsafe.Offsetof(ap.name), 16},
		{"ze_graph_argument_properties_t.type", unsafe.Offsetof(ap.argType), 272},
		{"ze_graph_argument_properties_t.dims", unsafe.Offsetof(ap.dims), 276},
		{"ze_graph_argument_properties_t.networkPrecision", unsafe.Offsetof(ap.networkPrecision), 296},
		{"ze_graph_argument_properties_t.devicePrecision", unsafe.Offsetof(ap.devicePrecision), 304},
		{"ze_graph_argument_properties_t.deviceLayout", unsafe.Offsetof(ap.deviceLayout), 308},
		// ze_graph_dditable_ext_t: the table magpie reads is 1.8's, and
		// later versions only append to it.
		{"ze_graph_dditable_ext_t.pfnDeviceGetGraphProperties", unsafe.Offsetof(ddi.pfnDeviceGetGraphProperties), 64},
		{"ze_graph_dditable_ext_t.pfnBuildLogGetString", unsafe.Offsetof(ddi.pfnBuildLogGetString), 120},
		{"ze_graph_dditable_ext_t.pfnGraphInitialize", unsafe.Offsetof(ddi.pfnGraphInitialize), 176},
	} {
		if f.got != f.want {
			t.Errorf("%s: %d in Go, %d in the header", f.name, f.got, f.want)
		}
	}
}

// With no loader, or one that has none of Level Zero's functions, there is
// no NPU and no error: the encoder reads on the CPU, as on a Mac.
func TestNoLoaderIsNoNPU(t *testing.T) {
	for name, sym := range map[string]func(string) uintptr{
		"no loader":       nil,
		"no ze functions": func(string) uintptr { return 0 },
	} {
		var d driverState
		probe(&d, sym)
		if d.found || d.err != nil {
			t.Errorf("%s: found %v, err %v; want no NPU and no error", name, d.found, d.err)
		}
	}
}

// Whatever this computer has, a probe that finds no NPU has no error.
func TestProbeWithoutNPUHasNoError(t *testing.T) {
	info, ok, err := Probe()
	if !ok && err != nil {
		t.Fatalf("no NPU, yet err %v", err)
	}
	t.Logf("NPU %v: %+v, err %v", ok, info, err)
}

func completeGraphDDI() zeGraphDDI {
	return zeGraphDDI{
		pfnCreate:                   1,
		pfnDestroy:                  2,
		pfnGetProperties:            3,
		pfnGetArgumentProperties:    4,
		pfnSetArgumentValue:         5,
		pfnAppendGraphInitialize:    6,
		pfnAppendGraphExecute:       7,
		pfnGetNativeBinary:          8,
		pfnDeviceGetGraphProperties: 9,
		pfnGraphInitialize:          10,
	}
}

func TestCheckGraphDDI(t *testing.T) {
	const (
		ver10 = 1<<16 | 0
		ver17 = 1<<16 | 7
	)

	ddi := completeGraphDDI()
	if err := checkGraphDDI(&ddi, zeGraphExtVer1_8); err != nil {
		t.Fatalf("complete v1.8 DDI rejected: %v", err)
	}

	v10 := completeGraphDDI()
	v10.pfnGraphInitialize = 0
	if err := checkGraphDDI(&v10, ver10); err != nil {
		t.Fatalf("v1.0 DDI with append init rejected: %v", err)
	}

	directOnly := completeGraphDDI()
	directOnly.pfnAppendGraphInitialize = 0
	if err := checkGraphDDI(&directOnly, zeGraphExtVer1_8); err != nil {
		t.Fatalf("v1.8 DDI with direct init only rejected: %v", err)
	}
	if err := checkGraphDDI(&directOnly, ver17); !errors.Is(err, errGraphDDIMissing) {
		t.Fatalf("v1.7 DDI without append init: got %v, want %v", err, errGraphDDIMissing)
	}

	noInit := completeGraphDDI()
	noInit.pfnAppendGraphInitialize = 0
	noInit.pfnGraphInitialize = 0
	if err := checkGraphDDI(&noInit, zeGraphExtVer1_8); !errors.Is(err, errGraphDDIMissing) {
		t.Fatalf("v1.8 DDI without initializer: got %v, want %v", err, errGraphDDIMissing)
	}

	if err := checkGraphDDI(nil, zeGraphExtVer1_8); !errors.Is(err, errGraphDDIMissing) {
		t.Fatalf("nil DDI: got %v, want %v", err, errGraphDDIMissing)
	}

	required := []struct {
		name  string
		clear func(*zeGraphDDI)
	}{
		{"pfnCreate", func(d *zeGraphDDI) { d.pfnCreate = 0 }},
		{"pfnDestroy", func(d *zeGraphDDI) { d.pfnDestroy = 0 }},
		{"pfnGetProperties", func(d *zeGraphDDI) { d.pfnGetProperties = 0 }},
		{"pfnGetArgumentProperties", func(d *zeGraphDDI) { d.pfnGetArgumentProperties = 0 }},
		{"pfnSetArgumentValue", func(d *zeGraphDDI) { d.pfnSetArgumentValue = 0 }},
		{"pfnAppendGraphExecute", func(d *zeGraphDDI) { d.pfnAppendGraphExecute = 0 }},
		{"pfnGetNativeBinary", func(d *zeGraphDDI) { d.pfnGetNativeBinary = 0 }},
		{"pfnDeviceGetGraphProperties", func(d *zeGraphDDI) { d.pfnDeviceGetGraphProperties = 0 }},
	}
	for _, tc := range required {
		t.Run(tc.name, func(t *testing.T) {
			d := completeGraphDDI()
			tc.clear(&d)
			if err := checkGraphDDI(&d, zeGraphExtVer1_8); !errors.Is(err, errGraphDDIMissing) {
				t.Fatalf("missing %s: got %v, want %v", tc.name, err, errGraphDDIMissing)
			}
		})
	}
}

func TestInitGraph(t *testing.T) {
	const ver17 = 1<<16 | 7

	t.Run("v1.8 direct succeeds", func(t *testing.T) {
		ddi := completeGraphDDI()
		var directFn, appendFn uintptr
		err := initGraph(zeGraphExtVer1_8, &ddi,
			func(fn uintptr) uint32 {
				directFn = fn
				return 0
			},
			func(fn uintptr) error {
				appendFn = fn
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if directFn != ddi.pfnGraphInitialize || appendFn != 0 {
			t.Fatalf("called direct=%d append=%d, want %d and 0", directFn, appendFn, ddi.pfnGraphInitialize)
		}
	})

	t.Run("v1.8 direct failure falls back to append", func(t *testing.T) {
		ddi := completeGraphDDI()
		var directFn, appendFn uintptr
		err := initGraph(zeGraphExtVer1_8, &ddi,
			func(fn uintptr) uint32 {
				directFn = fn
				return 0x78000001
			},
			func(fn uintptr) error {
				appendFn = fn
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if directFn != ddi.pfnGraphInitialize || appendFn != ddi.pfnAppendGraphInitialize {
			t.Fatalf("called direct=%d append=%d, want %d and %d", directFn, appendFn, ddi.pfnGraphInitialize, ddi.pfnAppendGraphInitialize)
		}
	})

	t.Run("v1.8 both fail", func(t *testing.T) {
		ddi := completeGraphDDI()
		appendErr := errors.New("pfnAppendGraphInitialize failed (0x78000002)")
		err := initGraph(zeGraphExtVer1_8, &ddi,
			func(uintptr) uint32 { return 0x78000001 },
			func(uintptr) error { return appendErr },
		)
		if err == nil {
			t.Fatal("want error when both initializers fail")
		}
		if !errors.Is(err, appendErr) || !strings.Contains(err.Error(), "pfnGraphInitialize") || !strings.Contains(err.Error(), "0x78000001") {
			t.Fatalf("error %q should include both failures", err)
		}
	})

	t.Run("v1.8 direct only fails explicitly", func(t *testing.T) {
		ddi := completeGraphDDI()
		ddi.pfnAppendGraphInitialize = 0
		appendCalled := false
		err := initGraph(zeGraphExtVer1_8, &ddi,
			func(uintptr) uint32 { return 0x78000001 },
			func(uintptr) error {
				appendCalled = true
				return nil
			},
		)
		if err == nil {
			t.Fatal("want error when direct init fails without append fallback")
		}
		if appendCalled || !strings.Contains(err.Error(), "pfnGraphInitialize") || !strings.Contains(err.Error(), "0x78000001") {
			t.Fatalf("appendCalled=%v err=%v", appendCalled, err)
		}
	})

	t.Run("pre-1.8 uses append only", func(t *testing.T) {
		ddi := completeGraphDDI()
		directCalled := false
		var appendFn uintptr
		err := initGraph(ver17, &ddi,
			func(uintptr) uint32 {
				directCalled = true
				return 0
			},
			func(fn uintptr) error {
				appendFn = fn
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if directCalled || appendFn != ddi.pfnAppendGraphInitialize {
			t.Fatalf("directCalled=%v appendFn=%d, want false and %d", directCalled, appendFn, ddi.pfnAppendGraphInitialize)
		}

		appendErr := errors.New("pfnAppendGraphInitialize failed (0x78000003)")
		err = initGraph(ver17, &ddi,
			func(uintptr) uint32 {
				directCalled = true
				return 0
			},
			func(uintptr) error { return appendErr },
		)
		if directCalled || !errors.Is(err, appendErr) {
			t.Fatalf("directCalled=%v err=%v, want false and %v", directCalled, err, appendErr)
		}
	})

	t.Run("no available initializer fails explicitly", func(t *testing.T) {
		noInit := completeGraphDDI()
		noInit.pfnAppendGraphInitialize = 0
		noInit.pfnGraphInitialize = 0

		pre18NoAppend := completeGraphDDI()
		pre18NoAppend.pfnAppendGraphInitialize = 0

		cases := []struct {
			name   string
			extVer uint32
			ddi    *zeGraphDDI
		}{
			{"nil ddi", zeGraphExtVer1_8, nil},
			{"v1.8 neither slot", zeGraphExtVer1_8, &noInit},
			{"v1.7 without append", ver17, &pre18NoAppend},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				called := false
				err := initGraph(tc.extVer, tc.ddi,
					func(uintptr) uint32 {
						called = true
						return 0
					},
					func(uintptr) error {
						called = true
						return nil
					},
				)
				if err == nil || called {
					t.Fatalf("got err=%v called=%v, want explicit error with no calls", err, called)
				}
			})
		}
	})
}
