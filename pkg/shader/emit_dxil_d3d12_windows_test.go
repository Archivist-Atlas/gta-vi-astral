//go:build windows

package shader

import (
	"encoding/binary"
	"syscall"
	"testing"
	"unsafe"
)

func comCallShaderTest(obj uintptr, slot uintptr, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + slot*unsafe.Sizeof(uintptr(0))))
	all := make([]uintptr, 1+len(args))
	all[0] = obj
	copy(all[1:], args)
	r, _, _ := syscall.SyscallN(fn, all...)
	return r
}

func TestEmitDXILCFGLoopAndBranchHardwareD3D12(t *testing.T) {
	d3d12 := syscall.NewLazyDLL("d3d12.dll")
	createDev := d3d12.NewProc("D3D12CreateDevice")
	serRootSig := d3d12.NewProc("D3D12SerializeRootSignature")
	if err := createDev.Find(); err != nil {
		t.Skipf("d3d12.dll indisponible: %v", err)
	}
	iidDevice := [16]byte{0xf1, 0x19, 0x98, 0x18, 0xb6, 0x1d, 0x57, 0x4b, 0xbe, 0x54, 0x18, 0x21, 0x33, 0x9b, 0x85, 0xf7}
	iidRootSig := [16]byte{0x66, 0x6b, 0x4a, 0xc5, 0xdf, 0x72, 0xe8, 0x4e, 0x8b, 0xe5, 0xa9, 0x46, 0xa1, 0x42, 0x92, 0x14}
	iidPSO := [16]byte{0xf3, 0x30, 0x5a, 0x76, 0x24, 0xf6, 0x6f, 0x4c, 0xa8, 0x28, 0xac, 0xe9, 0x48, 0x62, 0x24, 0x45}

	var dev uintptr
	hr, _, _ := createDev.Call(0, 0xc000, uintptr(unsafe.Pointer(&iidDevice[0])), uintptr(unsafe.Pointer(&dev)))
	if int32(hr) < 0 || dev == 0 {
		t.Skipf("D3D12CreateDevice échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(dev, 2)

	type rsDesc struct {
		NumParameters     uint32
		_pad0             uint32
		Parameters        uintptr
		NumStaticSamplers uint32
		_pad1             uint32
		StaticSamplers    uintptr
		Flags             uint32
		_pad2             uint32
	}
	desc := rsDesc{Flags: 0x01 | 0x400 | 0x800}
	var blob, errBlob uintptr
	hr, _, _ = serRootSig.Call(uintptr(unsafe.Pointer(&desc)), 1, uintptr(unsafe.Pointer(&blob)), uintptr(unsafe.Pointer(&errBlob)))
	if errBlob != 0 {
		defer comCallShaderTest(errBlob, 2)
	}
	if int32(hr) < 0 || blob == 0 {
		t.Fatalf("D3D12SerializeRootSignature échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(blob, 2)

	var rootSig uintptr
	hr = comCallShaderTest(dev, 16, 0, comCallShaderTest(blob, 3), comCallShaderTest(blob, 4), uintptr(unsafe.Pointer(&iidRootSig[0])), uintptr(unsafe.Pointer(&rootSig)))
	if int32(hr) < 0 || rootSig == 0 {
		t.Fatalf("CreateRootSignature échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(rootSig, 2)

	// RDNA2 CS avec vraie boucle (s_cbranch_scc1 back-edge) + MUBUF store bindless
	var code []byte
	w := func(u uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], u)
		code = append(code, b[:]...)
	}
	w((0b1011 << 28) | (0x00 << 23) | (4 << 16) | 0)                   // s_movk_i32 s4, 0
	w((0b0111111 << 25) | (3 << 17) | (0x01 << 9) | 128)               // v_mov_b32 v3, 0
	w((0x25 << 25) | (3 << 17) | (0 << 9) | (256 + 3))                 // v_add_nc_u32 v3, v3, v0
	w((0b1011 << 28) | (0x0F << 23) | (4 << 16) | 1)                   // s_addk_i32 s4, 1
	w((0b101111110 << 23) | (0x0A << 16) | (136 << 8) | 4)             // s_cmp_lt_u32 s4, 8
	w((0b101111111 << 23) | (0x05 << 16) | 0xFFFC)                     // s_cbranch_scc1 -4
	w((0b111000 << 26) | (0x1C << 18))                                 // buffer_store_dword
	w((128 << 24) | (0 << 16) | (3 << 8) | 0)
	w((0b101111111 << 23) | (0x01 << 16)) // s_endpgm

	csOut, err := EmitDXIL(&Container{}, NativeProgram{Stage: StageCS, Code: code})
	if err != nil {
		t.Fatalf("EmitDXIL CS Loop échoué : %v", err)
	}

	type bytecode struct {
		Ptr uintptr
		Len uintptr
	}
	type computePSODesc struct {
		RootSignature uintptr
		CS            bytecode
		NodeMask      uint32
		_pad0         uint32
		CachedPSO     bytecode
		Flags         uint32
		_pad1         uint32
	}
	csDesc := computePSODesc{
		RootSignature: rootSig,
		CS:            bytecode{Ptr: uintptr(unsafe.Pointer(&csOut.Bytecode[0])), Len: uintptr(len(csOut.Bytecode))},
	}
	var csPSO uintptr
	hr = comCallShaderTest(dev, 11, uintptr(unsafe.Pointer(&csDesc)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&csPSO)))
	if int32(hr) < 0 || csPSO == 0 {
		t.Fatalf("CreateComputePipelineState(EmitDXIL RDNA2 Loop) rejeté par D3D12 (hr=0x%08X, len=%d)", uint32(hr), len(csOut.Bytecode))
	}
	defer comCallShaderTest(csPSO, 2)
	t.Logf("SUCCÈS MATÉRIEL D3D12 : EmitDXIL RDNA2 CS Loop (CFG+Phi) accepté (len=%d, pso=0x%X)", len(csOut.Bytecode), csPSO)
}
