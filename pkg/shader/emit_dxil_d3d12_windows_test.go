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

func TestEmitDXILGraphicsVertexIDUserDataInt64HardwareD3D12(t *testing.T) {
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

	type rootDesc struct {
		ShaderRegister uint32
		RegisterSpace  uint32
	}
	type rootParam struct {
		ParamType uint32
		_pad0     uint32
		Data0     uint64
		Data1     uint64
		Vis       uint32
		_pad1     uint32
	}
	type descRange struct {
		RangeType                         uint32
		NumDescriptors                    uint32
		BaseShaderRegister                uint32
		RegisterSpace                     uint32
		OffsetInDescriptorsFromTableStart uint32
	}
	type staticSampler struct {
		Filter           uint32
		AddressU         uint32
		AddressV         uint32
		AddressW         uint32
		MipLODBias       float32
		MaxAnisotropy    uint32
		ComparisonFunc   uint32
		BorderColor      uint32
		MinLOD           float32
		MaxLOD           float32
		ShaderRegister   uint32
		RegisterSpace    uint32
		ShaderVisibility uint32
	}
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
	srvRange := descRange{RangeType: 0, NumDescriptors: 4, BaseShaderRegister: 0, RegisterSpace: 0, OffsetInDescriptorsFromTableStart: 0xFFFFFFFF}
	params := [4]rootParam{
		{ParamType: 2, Data0: 0, Vis: 1}, // CBV b0 VS
		{ParamType: 2, Data0: 1, Vis: 5}, // CBV b1 PS
		{ParamType: 0, Data0: 1, Data1: uint64(uintptr(unsafe.Pointer(&srvRange))), Vis: 5}, // SRV table t0..t3 PS
		{ParamType: 3, Data0: uint64(0) | (uint64(2) << 32), Vis: 0},                       // Root SRV t0, space 2 (Page Table 2 niveaux)
	}
	sampler := staticSampler{
		Filter: 0x15, AddressU: 3, AddressV: 3, AddressW: 3, MaxAnisotropy: 1, ComparisonFunc: 8, MaxLOD: 3.4028235e+38, ShaderRegister: 0, ShaderVisibility: 5,
	}
	desc := rsDesc{
		NumParameters:     4,
		Parameters:        uintptr(unsafe.Pointer(&params[0])),
		NumStaticSamplers: 1,
		StaticSamplers:    uintptr(unsafe.Pointer(&sampler)),
		Flags:             0x01 | 0x400 | 0x800,
	}
	var blob, errBlob uintptr
	hr, _, _ = serRootSig.Call(uintptr(unsafe.Pointer(&desc)), 1, uintptr(unsafe.Pointer(&blob)), uintptr(unsafe.Pointer(&errBlob)))
	if errBlob != 0 {
		defer comCallShaderTest(errBlob, 2)
	}
	if int32(hr) < 0 || blob == 0 {
		t.Fatalf("D3D12SerializeRootSignature Graphics échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(blob, 2)

	var rootSig uintptr
	hr = comCallShaderTest(dev, 16, 0, comCallShaderTest(blob, 3), comCallShaderTest(blob, 4), uintptr(unsafe.Pointer(&iidRootSig[0])), uintptr(unsafe.Pointer(&rootSig)))
	if int32(hr) < 0 || rootSig == 0 {
		t.Fatalf("CreateRootSignature Graphics échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(rootSig, 2)

	// RDNA2 VS : utilise v0 (SV_VertexID via LoadInputI32), v1 (SV_InstanceID), UserData s0..s3,
	// SMEM dynamique (s_load_dword s4, s[0:1], s2), v_mul_hi_u32 (FlagInt64), v_bfrev_b32, s_bcnt1_i32_b32, export pos0.
	var vsCode []byte
	wVS := func(u uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], u)
		vsCode = append(vsCode, b[:]...)
	}
	// s_load_dword s4, s[0:1], s2 (SMEM dynamique soff=s2)
	wVS((0b111101 << 26) | (0x00 << 18) | (4 << 6) | 0)
	wVS(2 << 25)
	// s_bcnt1_i32_b32 s5, s4 (SOP1 op=0x08)
	wVS((0b101111101 << 23) | (5 << 16) | (0x08 << 8) | 4)
	// v_bfrev_b32 v2, v0 (VOP1 op=0x38)
	wVS((0b0111111 << 25) | (2 << 17) | (0x38 << 9) | (256 + 0))
	// v_mul_hi_u32 v3, v2, v1 (VOP3 op=0x16A)
	wVS((0b110101 << 26) | (0x16A << 16) | 3)
	wVS((256 + 2) | ((256 + 1) << 9))
	// v_cvt_f32_u32 v4, v3 (VOP1 op=0x06)
	wVS((0b0111111 << 25) | (4 << 17) | (0x06 << 9) | (256 + 3))
	// exp pos0, v4, v4, v4, v4 done
	wVS((0b111110 << 26) | (1 << 11) | (12 << 4) | 0xF)
	wVS(4 | (4 << 8) | (4 << 16) | (4 << 24))
	// s_endpgm
	wVS((0b101111111 << 23) | (0x01 << 16))

	// RDNA2 PS : lit UserData s0, calcule v_dot2_f32_f16, export mrt0
	var psCode []byte
	wPS := func(u uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], u)
		psCode = append(psCode, b[:]...)
	}
	// v_mov_b32 v0, s0
	wPS((0b0111111 << 25) | (0 << 17) | (0x01 << 9) | 0)
	// v_dot2_f32_f16 v1, v0, v0, v0 (VOP3P op=0x13)
	wPS((0b110011 << 26) | (0x13 << 16) | 1)
	wPS((256 + 0) | ((256 + 0) << 9) | ((256 + 0) << 18))
	// exp mrt0, v1, v1, v1, v1 done
	wPS((0b111110 << 26) | (1 << 11) | (0 << 4) | 0xF)
	wPS(1 | (1 << 8) | (1 << 16) | (1 << 24))
	// s_endpgm
	wPS((0b101111111 << 23) | (0x01 << 16))

	vsOut, err := EmitDXIL(&Container{}, NativeProgram{Stage: StageVS, Code: vsCode})
	if err != nil {
		t.Fatalf("EmitDXIL VS (VertexID+UserData+Int64) échoué : %v", err)
	}
	psOut, err := EmitDXIL(&Container{}, NativeProgram{Stage: StagePS, Code: psCode})
	if err != nil {
		t.Fatalf("EmitDXIL PS (UserData+dot2) échoué : %v", err)
	}

	type bytecode struct {
		Ptr uintptr
		Len uintptr
	}
	type rtBlendDesc struct {
		BlendEnable           int32
		LogicOpEnable         int32
		SrcBlend              uint32
		DestBlend             uint32
		BlendOp               uint32
		SrcBlendAlpha         uint32
		DestBlendAlpha        uint32
		BlendOpAlpha          uint32
		LogicOp               uint32
		RenderTargetWriteMask uint8
		_pad                  [3]byte
	}
	type blendDesc struct {
		AlphaToCoverageEnable  int32
		IndependentBlendEnable int32
		RenderTarget           [8]rtBlendDesc
	}
	type rasterizerDesc struct {
		FillMode              uint32
		CullMode              uint32
		FrontCounterClockwise int32
		DepthBias             int32
		DepthBiasClamp        float32
		SlopeScaledDepthBias  float32
		DepthClipEnable       int32
		MultisampleEnable     int32
		AntialiasedLineEnable int32
		ForcedSampleCount     uint32
		ConservativeRaster    uint32
	}
	type depthStencilOpDesc struct {
		StencilFailOp      uint32
		StencilDepthFailOp uint32
		StencilPassOp      uint32
		StencilFunc        uint32
	}
	type depthStencilDesc struct {
		DepthEnable      int32
		DepthWriteMask   uint32
		DepthFunc        uint32
		StencilEnable    int32
		StencilReadMask  uint8
		StencilWriteMask uint8
		_pad             [2]byte
		FrontFace        depthStencilOpDesc
		BackFace         depthStencilOpDesc
	}
	type streamOutputDesc struct {
		SODeclaration    uintptr
		NumEntries       uint32
		_pad0            uint32
		BufferStrides    uintptr
		NumStrides       uint32
		RasterizedStream uint32
	}
	type inputLayoutDesc struct {
		InputElementDescs uintptr
		NumElements       uint32
		_pad              uint32
	}
	type sampleDesc struct {
		Count   uint32
		Quality uint32
	}
	type gfxPSODesc struct {
		RootSignature         uintptr
		VS                    bytecode
		PS                    bytecode
		DS                    bytecode
		HS                    bytecode
		GS                    bytecode
		StreamOutput          streamOutputDesc
		BlendState            blendDesc
		SampleMask            uint32
		RasterizerState       rasterizerDesc
		DepthStencilState     depthStencilDesc
		InputLayout           inputLayoutDesc
		IBStripCutValue       uint32
		PrimitiveTopologyType uint32
		NumRenderTargets      uint32
		RTVFormats            [8]uint32
		DSVFormat             uint32
		SampleDesc            sampleDesc
		NodeMask              uint32
		_pad0                 uint32
		CachedPSO             bytecode
		Flags                 uint32
		_pad1                 uint32
	}
	var psoDesc gfxPSODesc
	psoDesc.RootSignature = rootSig
	psoDesc.VS = bytecode{Ptr: uintptr(unsafe.Pointer(&vsOut.Bytecode[0])), Len: uintptr(len(vsOut.Bytecode))}
	psoDesc.PS = bytecode{Ptr: uintptr(unsafe.Pointer(&psOut.Bytecode[0])), Len: uintptr(len(psOut.Bytecode))}
	psoDesc.BlendState.RenderTarget[0] = rtBlendDesc{
		SrcBlend: 2, DestBlend: 1, BlendOp: 1, SrcBlendAlpha: 2, DestBlendAlpha: 1, BlendOpAlpha: 1, RenderTargetWriteMask: 0x0F,
	}
	psoDesc.SampleMask = 0xFFFFFFFF
	psoDesc.RasterizerState = rasterizerDesc{FillMode: 3, CullMode: 1, DepthClipEnable: 1}
	psoDesc.PrimitiveTopologyType = 3 // TRIANGLE
	psoDesc.NumRenderTargets = 1
	psoDesc.RTVFormats[0] = 28 // R8G8B8A8_UNORM
	psoDesc.SampleDesc = sampleDesc{Count: 1}

	var gfxPSO uintptr
	hr = comCallShaderTest(dev, 10, uintptr(unsafe.Pointer(&psoDesc)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&gfxPSO)))
	if int32(hr) < 0 || gfxPSO == 0 {
		t.Fatalf("CreateGraphicsPipelineState(EmitDXIL VertexID+UserData+Int64) rejeté par D3D12 (hr=0x%08X, vsLen=%d, psLen=%d)",
			uint32(hr), len(vsOut.Bytecode), len(psOut.Bytecode))
	}
	defer comCallShaderTest(gfxPSO, 2)
	t.Logf("SUCCÈS MATÉRIEL D3D12 : EmitDXIL Graphics VS(SV_VertexID+UserData+SMEM+Int64) + PS(UserData+dot2) accepté (vs=%dB, ps=%dB, pso=0x%X)",
		len(vsOut.Bytecode), len(psOut.Bytecode), gfxPSO)
}
