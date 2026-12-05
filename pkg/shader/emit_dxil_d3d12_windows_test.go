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

	type rootDesc struct {
		ShaderRegister uint32
		RegisterSpace  uint32
	}
	type rootParam struct {
		ParameterType uint32
		_pad0         uint32
		Desc          rootDesc
		_pad1         [2]uint32
		ShaderVis     uint32
		_pad2         uint32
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
	params := []rootParam{
		{ParameterType: 3, Desc: rootDesc{ShaderRegister: 0, RegisterSpace: 2}, ShaderVis: 0}, // Root SRV t0, space 2 (PageTable)
	}
	desc := rsDesc{
		NumParameters: uint32(len(params)),
		Parameters:    uintptr(unsafe.Pointer(&params[0])),
		Flags:         0x01 | 0x400 | 0x800,
	}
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

func TestEmitDXILMeshShaderDispatchHardwareD3D12(t *testing.T) {
	d3d12 := syscall.NewLazyDLL("d3d12.dll")
	createDev := d3d12.NewProc("D3D12CreateDevice")
	serRootSig := d3d12.NewProc("D3D12SerializeRootSignature")
	if err := createDev.Find(); err != nil {
		t.Skipf("d3d12.dll indisponible: %v", err)
	}
	iidDevice2 := [16]byte{0x1e, 0xa4, 0xba, 0x30, 0x5b, 0xb1, 0x5c, 0x47, 0xa0, 0xbb, 0x1a, 0xf5, 0xc5, 0xb6, 0x43, 0x28}
	iidRootSig := [16]byte{0x66, 0x6b, 0x4a, 0xc5, 0xdf, 0x72, 0xe8, 0x4e, 0x8b, 0xe5, 0xa9, 0x46, 0xa1, 0x42, 0x92, 0x14}
	iidPSO := [16]byte{0xf3, 0x30, 0x5a, 0x76, 0x24, 0xf6, 0x6f, 0x4c, 0xa8, 0x28, 0xac, 0xe9, 0x48, 0x62, 0x24, 0x45}
	iidQueue := [16]byte{0xa6, 0x70, 0xc8, 0x0e, 0x7e, 0x5d, 0x22, 0x4c, 0x8c, 0xfc, 0x5b, 0xaa, 0xe0, 0x76, 0x16, 0xed}
	iidAlloc := [16]byte{0xe4, 0xde, 0x02, 0x61, 0x59, 0xaf, 0x09, 0x4b, 0xb9, 0x99, 0xb4, 0x4d, 0x73, 0xf0, 0x9b, 0x24}
	iidList6 := [16]byte{0x90, 0x78, 0x82, 0xc3, 0x48, 0xe5, 0xfa, 0x4c, 0x96, 0xcf, 0x56, 0x89, 0xa9, 0x37, 0x0f, 0x80}
	iidHeap := [16]byte{0x1d, 0x47, 0xfb, 0x8e, 0x6c, 0x61, 0x49, 0x4f, 0x90, 0xf7, 0x12, 0x7b, 0xb7, 0x63, 0xfa, 0x51}
	iidRes := [16]byte{0xbe, 0x42, 0x64, 0x69, 0x2e, 0xa7, 0x59, 0x40, 0xbc, 0x79, 0x5b, 0x5c, 0x98, 0x04, 0x0f, 0xad}
	iidFence := [16]byte{0xcf, 0x3d, 0x75, 0x0a, 0xd8, 0xc4, 0x91, 0x4b, 0xad, 0xf6, 0xbe, 0x5a, 0x60, 0xd9, 0x5a, 0x76}

	var dev uintptr
	hr, _, _ := createDev.Call(0, 0xc000, uintptr(unsafe.Pointer(&iidDevice2[0])), uintptr(unsafe.Pointer(&dev)))
	if int32(hr) < 0 || dev == 0 {
		t.Skipf("D3D12CreateDevice(ID3D12Device2) échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(dev, 2)

	// RDNA2 Mesh Shader reproduisant exactement le prologue Wave64 de GTA VI :
	// - v0 = (waveIdx << 6) + lane (via s_bfe_u32 s3, v_mbcnt_lo/hi, v_lshl_add_u32)
	// - v_cmpx_gt_u32 exec, 3, v0 ; s_cbranch_execz +end
	// - 3 sommets plein écran : (-1,-1,0,1), (3,-1,0,1), (-1,3,0,1)
	// - thread 0 : exp prim (0, 1, 2) = 0 | (1<<10) | (2<<20) ; threads 1..2 : culled (0x80000000)
	msWords := []uint32{
		// v_mbcnt_lo_u32_b32 v0, -1, 0 (op=0x365, vdst=0)
		0xD7650000, 0x000100C1,
		// s_bfe_u32 s3, s3, 0x00040018
		0x9383FF03, 0x00040018,
		// v_mbcnt_hi_u32_b32 v0, -1, v0 (op=0x366, vdst=0)
		0xD7660000, 0x000200C1,
		// v_lshl_add_u32 v0, s3, 6, v0 (op=0x346, vdst=0, src0=s3, src1=0x86(6), src2=v0(0x100))
		0xD7460000, 0x04010C03,
		// v_cmpx_gt_u32 exec, 3, v0 (VOPC op=0xD4, src0=0x83(3), vsrc1=0)
		0x7DA80083,
		// s_cbranch_execz +18 dwords -> s_endpgm
		0xBF880012,
		// v1 = -1.0 (0xBF800000), v2 = -1.0, v3 = 0.0, v4 = 1.0
		0x7E0202FF, 0xBF800000, // v_mov_b32 v1, -1.0
		0x7E0402FF, 0xBF800000, // v_mov_b32 v2, -1.0
		0x7E060280,             // v_mov_b32 v3, 0
		0x7E0802F2,             // v_mov_b32 v4, 1.0
		// if v0 == 1 -> v1 = 3.0
		0x7D840081,             // v_cmp_eq_u32 vcc, 1, v0
		0x020202FF, 0x40400000, // v_cndmask_b32 v1, 3.0, v1, vcc -> wait: cndmask(src0=false, src1=true) -> false=v1, true=3.0 -> put lit in src0? No, use v5=3.0!
		// Let's keep it super clean: v5 = 3.0, v_cndmask_b32 v1, v1, v5 (src0=v1, vsrc1=v5)
	}
	_ = msWords
	encodeWords := func(ws []uint32) []byte {
		out := make([]byte, len(ws)*4)
		for i, w := range ws {
			out[i*4] = byte(w)
			out[i*4+1] = byte(w >> 8)
			out[i*4+2] = byte(w >> 16)
			out[i*4+3] = byte(w >> 24)
		}
		return out
	}
	msCode := encodeWords([]uint32{
		// 0: v_mbcnt_lo_u32_b32 v0, -1, 0
		0xD7650000, 0x000100C1,
		// 2: s_bfe_u32 s3, s3, 0x00040018
		0x9383FF03, 0x00040018,
		// 4: v_mbcnt_hi_u32_b32 v0, -1, v0
		0xD7660000, 0x000200C1,
		// 6: v_lshl_add_u32 v0, s3, 6, v0
		0xD7460000, 0x04010C03,
		// 8: v_cmpx_gt_u32 exec, 3, v0
		0x7DA80083,
		// 9: s_cbranch_execz +21 dwords -> dword 31 (s_endpgm)
		0xBF880015,
		// 10: v_mov_b32 v1, -1.0
		0x7E0202FF, 0xBF800000,
		// 12: v_mov_b32 v2, -1.0
		0x7E0402FF, 0xBF800000,
		// 14: v_mov_b32 v3, 0
		0x7E060280,
		// 15: v_mov_b32 v4, 1.0
		0x7E0802F2,
		// 16: v_mov_b32 v5, 3.0
		0x7E0A02FF, 0x40400000,
		// 18: v_cmp_eq_u32 vcc, 1, v0
		0x7D840081,
		// 19: v_cndmask_b32 v1, v1, v5 (op=0x01, vdst=1, vsrc1=5, src0=v1(0x101))
		0x02020B01,
		// 20: v_cmp_eq_u32 vcc, 2, v0
		0x7D840082,
		// 21: v_cndmask_b32 v2, v2, v5 (op=0x01, vdst=2, vsrc1=5, src0=v2(0x102))
		0x02040B02,
		// 22: exp pos0 v1, v2, v3, v4 (target=12, en=0xF)
		0xF80000CF, 0x04030201,
		// 24: v_mov_b32 v6, 0x00200400 (i0=0, i1=1<<10, i2=2<<20)
		0x7E0C02FF, 0x00200400,
		// 26: v_mov_b32 v7, 0x80000000 (culled)
		0x7E0E02FF, 0x80000000,
		// 28: v_cmp_eq_u32 vcc, 0, v0
		0x7D840080,
		// 29: v_cndmask_b32 v6, v7, v6 (src0=v7(0x107), vsrc1=v6(6), vdst=6)
		0x020C0D07,
		// 30: exp prim v6 (target=20, en=0x1) -> wait: 2 dwords = 30..31, so s_endpgm is at 32 -> branch +22!
		0xF8000141, 0x00000006,
		// 32: s_endpgm
		0xBF810000,
	})
	// Patch branch offset at dword 9: from PC=10 to PC=32 is +22 dwords (0x16)
	msCode[9*4] = 0x16

	psCode := encodeWords([]uint32{
		0x7E0002F2,             // v_mov_b32 v0, 1.0
		0x7E0202F0,             // v_mov_b32 v1, 0.5
		0x7E040280,             // v_mov_b32 v2, 0.0
		0x7E0602F2,             // v_mov_b32 v3, 1.0
		0xF800080F, 0x03020100, // exp mrt0 v0, v1, v2, v3 done
		0xBF810000,             // s_endpgm
	})

	msOut, err := EmitDXIL(nil, NativeProgram{Stage: StageMS, Wave64: true, Code: msCode})
	if err != nil {
		t.Fatalf("EmitDXIL(MS) échoué: %v", err)
	}
	psOut, err := EmitDXIL(nil, NativeProgram{Stage: StagePS, Code: psCode})
	if err != nil {
		t.Fatalf("EmitDXIL(PS) échoué: %v", err)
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
	desc := rsDesc{Flags: 0x400 | 0x800}
	var blob, errBlob uintptr
	hr, _, _ = serRootSig.Call(uintptr(unsafe.Pointer(&desc)), 1, uintptr(unsafe.Pointer(&blob)), uintptr(unsafe.Pointer(&errBlob)))
	if errBlob != 0 {
		defer comCallShaderTest(errBlob, 2)
	}
	if int32(hr) < 0 || blob == 0 {
		t.Fatalf("SerializeRootSignature échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(blob, 2)
	var rootSig uintptr
	hr = comCallShaderTest(dev, 16, 0, comCallShaderTest(blob, 3), comCallShaderTest(blob, 4), uintptr(unsafe.Pointer(&iidRootSig[0])), uintptr(unsafe.Pointer(&rootSig)))
	if int32(hr) < 0 || rootSig == 0 {
		t.Fatalf("CreateRootSignature échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(rootSig, 2)

	type bc struct {
		Ptr uintptr
		Len uintptr
	}
	type rtBlend struct {
		BlendEnable, LogicOpEnable                                               int32
		SrcBlend, DestBlend, BlendOp, SrcBlendAlpha, DestBlendAlpha, BlendOpAlpha uint32
		LogicOp                                                                  uint32
		WriteMask                                                                uint8
		_pad                                                                     [3]byte
	}
	type blendDesc struct {
		AlphaToCoverage, IndependentBlend int32
		RT                                [8]rtBlend
	}
	type rastDesc struct {
		FillMode, CullMode          uint32
		FrontCCW, DepthBias         int32
		DepthBiasClamp, SlopeBias   float32
		DepthClip, MSAA, AALine     int32
		ForcedSamples, Conservative uint32
	}
	type subRS struct {
		Typ, Pad uint32
		RS       uintptr
	}
	type subBC struct {
		Typ, Pad uint32
		BC       bc
	}
	type subBlend struct {
		Typ uint32
		B   blendDesc
		Pad uint32
	}
	type subRast struct {
		Typ uint32
		R   rastDesc
	}
	type subRTVs struct {
		Typ  uint32
		Fmts [8]uint32
		Num  uint32
	}
	type subSample struct {
		Typ, Count, Quality, Pad uint32
	}
	type meshStream struct {
		RS   subRS
		MS   subBC
		PS   subBC
		Bld  subBlend
		Rast subRast
		RTV  subRTVs
		Smp  subSample
	}
	var bld blendDesc
	bld.RT[0] = rtBlend{SrcBlend: 2, DestBlend: 1, BlendOp: 1, SrcBlendAlpha: 2, DestBlendAlpha: 1, BlendOpAlpha: 1, WriteMask: 0x0F}
	stream := meshStream{
		RS:   subRS{Typ: 0, RS: rootSig},
		MS:   subBC{Typ: 25, BC: bc{Ptr: uintptr(unsafe.Pointer(&msOut.Bytecode[0])), Len: uintptr(len(msOut.Bytecode))}},
		PS:   subBC{Typ: 2, BC: bc{Ptr: uintptr(unsafe.Pointer(&psOut.Bytecode[0])), Len: uintptr(len(psOut.Bytecode))}},
		Bld:  subBlend{Typ: 8, B: bld},
		Rast: subRast{Typ: 10, R: rastDesc{FillMode: 3, CullMode: 1, DepthClip: 1}},
		RTV:  subRTVs{Typ: 15, Fmts: [8]uint32{28}, Num: 1},
		Smp:  subSample{Typ: 17, Count: 1},
	}
	type streamDesc struct {
		Size uintptr
		Ptr  uintptr
	}
	sd := streamDesc{Size: unsafe.Sizeof(stream), Ptr: uintptr(unsafe.Pointer(&stream))}
	var pso uintptr
	hr = comCallShaderTest(dev, 47, uintptr(unsafe.Pointer(&sd)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&pso)))
	if int32(hr) < 0 || pso == 0 {
		t.Fatalf("CreatePipelineState(Mesh) échoué (0x%08X)", uint32(hr))
	}
	defer comCallShaderTest(pso, 2)

	// Queue, Allocator, CmdList6, RTV Heap, 16x16 RT, Readback, Fence
	type queueDesc struct {
		Type, Priority, Flags, NodeMask uint32
	}
	qd := queueDesc{}
	var queue uintptr
	hr = comCallShaderTest(dev, 8, uintptr(unsafe.Pointer(&qd)), uintptr(unsafe.Pointer(&iidQueue[0])), uintptr(unsafe.Pointer(&queue)))
	if int32(hr) < 0 {
		t.Fatalf("CreateCommandQueue: 0x%08X", uint32(hr))
	}
	defer comCallShaderTest(queue, 2)

	var alloc uintptr
	hr = comCallShaderTest(dev, 9, 0, uintptr(unsafe.Pointer(&iidAlloc[0])), uintptr(unsafe.Pointer(&alloc)))
	if int32(hr) < 0 {
		t.Fatalf("CreateCommandAllocator: 0x%08X", uint32(hr))
	}
	defer comCallShaderTest(alloc, 2)

	var cl uintptr
	hr = comCallShaderTest(dev, 12, 0, 0, alloc, pso, uintptr(unsafe.Pointer(&iidList6[0])), uintptr(unsafe.Pointer(&cl)))
	if int32(hr) < 0 {
		t.Fatalf("CreateCommandList(List6): 0x%08X", uint32(hr))
	}
	defer comCallShaderTest(cl, 2)

	type heapDesc struct {
		Type, Num, Flags, NodeMask uint32
	}
	hd := heapDesc{Type: 2 /* RTV */, Num: 1}
	var rtvHeap uintptr
	hr = comCallShaderTest(dev, 14, uintptr(unsafe.Pointer(&hd)), uintptr(unsafe.Pointer(&iidHeap[0])), uintptr(unsafe.Pointer(&rtvHeap)))
	if int32(hr) < 0 {
		t.Fatalf("CreateDescriptorHeap(RTV): 0x%08X", uint32(hr))
	}
	defer comCallShaderTest(rtvHeap, 2)
	var rtvCPU uintptr
	retRTV := comCallShaderTest(rtvHeap, 9, uintptr(unsafe.Pointer(&rtvCPU)))
	if rtvCPU == 0 {
		rtvCPU = retRTV
	}

	type heapProps struct {
		Type, CPUPage, MemPool, Creation, Visible uint32
	}
	type resDesc struct {
		Dim              uint32
		_pad0            uint32
		Align, Width     uint64
		Height           uint32
		Depth, Mips      uint16
		Format           uint32
		SampleCnt, Qual  uint32
		Layout, Flags    uint32
	}
	defHP := heapProps{Type: 1, Creation: 1, Visible: 1}
	rtDesc := resDesc{Dim: 3, Width: 16, Height: 16, Depth: 1, Mips: 1, Format: 28, SampleCnt: 1, Flags: 1}
	var rtRes uintptr
	hr = comCallShaderTest(dev, 27, uintptr(unsafe.Pointer(&defHP)), 0, uintptr(unsafe.Pointer(&rtDesc)), 4 /* RENDER_TARGET */, 0, uintptr(unsafe.Pointer(&iidRes[0])), uintptr(unsafe.Pointer(&rtRes)))
	if int32(hr) < 0 {
		t.Fatalf("CreateCommittedResource(RT): 0x%08X", uint32(hr))
	}
	defer comCallShaderTest(rtRes, 2)
	comCallShaderTest(dev, 20, rtRes, 0, rtvCPU)

	rbHP := heapProps{Type: 3 /* READBACK */, Creation: 1, Visible: 1}
	rbDesc := resDesc{Dim: 1, Width: 256 * 16, Height: 1, Depth: 1, Mips: 1, SampleCnt: 1, Layout: 1}
	var rbRes uintptr
	hr = comCallShaderTest(dev, 27, uintptr(unsafe.Pointer(&rbHP)), 0, uintptr(unsafe.Pointer(&rbDesc)), 0x400 /* COPY_DEST */, 0, uintptr(unsafe.Pointer(&iidRes[0])), uintptr(unsafe.Pointer(&rbRes)))
	if int32(hr) < 0 {
		t.Fatalf("CreateCommittedResource(RB): 0x%08X", uint32(hr))
	}
	defer comCallShaderTest(rbRes, 2)

	// Record: Clear black, Viewport/Scissor 16x16, RootSig, OMSetRenderTargets, DispatchMesh(1,1,1), Copy to Readback
	clr := [4]float32{0, 0, 0, 1}
	comCallShaderTest(cl, 48, rtvCPU, uintptr(unsafe.Pointer(&clr[0])), 0, 0)
	vp := [6]float32{0, 0, 16, 16, 0, 1}
	sc := [4]int32{0, 0, 16, 16}
	comCallShaderTest(cl, 21, 1, uintptr(unsafe.Pointer(&vp[0])))
	comCallShaderTest(cl, 22, 1, uintptr(unsafe.Pointer(&sc[0])))
	comCallShaderTest(cl, 30, rootSig)
	comCallShaderTest(cl, 46, 1, uintptr(unsafe.Pointer(&rtvCPU)), 0, 0)
	comCallShaderTest(cl, 79, 1, 1, 1) // DispatchMesh(1, 1, 1)

	type barrier struct {
		Type, Flags       uint32
		Res               uintptr
		Sub, Before, After, Pad uint32
	}
	br := barrier{Res: rtRes, Sub: 0xFFFFFFFF, Before: 4, After: 0x800}
	comCallShaderTest(cl, 26, 1, uintptr(unsafe.Pointer(&br)))
	type copyLoc struct {
		Res                         uintptr
		Type                        uint32
		_pad0                       uint32
		Off                         uint64
		Format, W, H, D, RowPitch   uint32
		_pad1                       uint32
	}
	dstLoc := copyLoc{Res: rbRes, Type: 1, Format: 28, W: 16, H: 16, D: 1, RowPitch: 256}
	srcLoc := copyLoc{Res: rtRes, Type: 0}
	comCallShaderTest(cl, 16, uintptr(unsafe.Pointer(&dstLoc)), 0, 0, 0, uintptr(unsafe.Pointer(&srcLoc)), 0)
	if hr = comCallShaderTest(cl, 9); int32(hr) < 0 {
		t.Fatalf("CmdList::Close: 0x%08X", uint32(hr))
	}

	lists := [1]uintptr{cl}
	comCallShaderTest(queue, 10, 1, uintptr(unsafe.Pointer(&lists[0])))
	var fence uintptr
	comCallShaderTest(dev, 36, 0, 0, uintptr(unsafe.Pointer(&iidFence[0])), uintptr(unsafe.Pointer(&fence)))
	defer comCallShaderTest(fence, 2)
	comCallShaderTest(queue, 14, fence, 1)
	for comCallShaderTest(fence, 8) < 1 {
	}

	var ptr uintptr
	comCallShaderTest(rbRes, 8, 0, 0, uintptr(unsafe.Pointer(&ptr)))
	pix := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&ptr))), 256*16)
	off := 8*256 + 8*4
	r, g, b, a := pix[off], pix[off+1], pix[off+2], pix[off+3]
	comCallShaderTest(rbRes, 9, 0, 0)
	if r < 250 || g < 120 || g > 135 || b > 5 || a < 250 {
		t.Fatalf("PIXEL MESH SHADER INATTENDU (8,8) = (%d,%d,%d,%d), attendu (255,128,0,255) !", r, g, b, a)
	}
	t.Logf("SUCCÈS MATÉRIEL D3D12 DISPATCHMESH : pixel (8,8) = (%d,%d,%d,%d) rendu par RDNA2->DXIL StageMS Wave64 + StagePS !", r, g, b, a)
}
