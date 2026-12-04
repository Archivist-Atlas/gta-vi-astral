//go:build windows

package dxil

import (
	"syscall"
	"testing"
	"unsafe"
)

func comCallTest(obj uintptr, slot uintptr, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + slot*unsafe.Sizeof(uintptr(0))))
	all := make([]uintptr, 1+len(args))
	all[0] = obj
	copy(all[1:], args)
	r, _, _ := syscall.SyscallN(fn, all...)
	return r
}

func TestDXILHardwareCreatePSOOnWindowsD3D12(t *testing.T) {
	d3d12 := syscall.NewLazyDLL("d3d12.dll")
	createDev := d3d12.NewProc("D3D12CreateDevice")
	serRootSig := d3d12.NewProc("D3D12SerializeRootSignature")
	if err := createDev.Find(); err != nil {
		t.Skipf("d3d12.dll indisponible: %v", err)
	}

	// IID_ID3D12Device = {189819f1-1db6-4b57-be54-1821339b85f7}
	iidDevice := [16]byte{0xf1, 0x19, 0x98, 0x18, 0xb6, 0x1d, 0x57, 0x4b, 0xbe, 0x54, 0x18, 0x21, 0x33, 0x9b, 0x85, 0xf7}
	// IID_ID3D12RootSignature = {c54a6b66-72df-4ee8-8be5-a946a1429214}
	iidRootSig := [16]byte{0x66, 0x6b, 0x4a, 0xc5, 0xdf, 0x72, 0xe8, 0x4e, 0x8b, 0xe5, 0xa9, 0x46, 0xa1, 0x42, 0x92, 0x14}
	// IID_ID3D12PipelineState = {765a30f3-f624-4c6f-a828-ace948622445}
	iidPSO := [16]byte{0xf3, 0x30, 0x5a, 0x76, 0x24, 0xf6, 0x6f, 0x4c, 0xa8, 0x28, 0xac, 0xe9, 0x48, 0x62, 0x24, 0x45}

	var dev uintptr
	hr, _, _ := createDev.Call(0, 0xc000 /* D3D_FEATURE_LEVEL_12_0 */, uintptr(unsafe.Pointer(&iidDevice[0])), uintptr(unsafe.Pointer(&dev)))
	if int32(hr) < 0 || dev == 0 {
		t.Skipf("D3D12CreateDevice échoué (0x%08X)", uint32(hr))
	}
	defer comCallTest(dev, 2) // Release

	// Root Signature SM 6.6 Bindless : CBV_SRV_UAV_HEAP_DIRECTLY_INDEXED (0x400) | SAMPLER_HEAP_DIRECTLY_INDEXED (0x800)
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
		defer comCallTest(errBlob, 2)
	}
	if int32(hr) < 0 || blob == 0 {
		t.Fatalf("D3D12SerializeRootSignature échoué (0x%08X)", uint32(hr))
	}
	defer comCallTest(blob, 2)

	bPtr := comCallTest(blob, 3)
	bLen := comCallTest(blob, 4)
	var rootSig uintptr
	hr = comCallTest(dev, 16, 0, bPtr, bLen, uintptr(unsafe.Pointer(&iidRootSig[0])), uintptr(unsafe.Pointer(&rootSig)))
	if int32(hr) < 0 || rootSig == 0 {
		t.Fatalf("CreateRootSignature échoué (0x%08X)", uint32(hr))
	}
	defer comCallTest(rootSig, 2)

	// 1. Test Compute Shader SM 6.6 Bindless sur le vrai pilote D3D12 Windows !
	cs := NewShader(StageCS)
	cs.Threads = [3]uint32{64, 1, 1}
	tid := cs.ThreadID(cs.Entry, 0)
	h := cs.CreateHandleFromHeap(cs.Entry, cs.M.I32(0), false, false, 11|0x1000, 0)
	off := cs.M.Bin(cs.Entry, BinShl, tid, cs.M.I32(2))
	cs.RawBufferStoreI32(cs.Entry, h, off, tid, cs.M.Undef(cs.T.I32), cs.M.Undef(cs.T.I32), cs.M.Undef(cs.T.I32), 1)
	cs.M.Terminate(cs.Entry, Term{Kind: TermRet})
	csBC := cs.Finish()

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
		CS:            bytecode{Ptr: uintptr(unsafe.Pointer(&csBC[0])), Len: uintptr(len(csBC))},
	}
	var csPSO uintptr
	hr = comCallTest(dev, 11, uintptr(unsafe.Pointer(&csDesc)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&csPSO)))
	if int32(hr) < 0 || csPSO == 0 {
		t.Fatalf("CreateComputePipelineState(DXIL SM 6.6 Bindless) rejeté par le pilote D3D12 (hr=0x%08X, len=%d)", uint32(hr), len(csBC))
	}
	defer comCallTest(csPSO, 2)
	t.Logf("SUCCÈS MATÉRIEL D3D12 : Compute PSO DXIL SM 6.6 Bindless accepté (len=%d, pso=0x%X)", len(csBC), csPSO)

	// 2. Test Graphics PSO (VS + PS DXIL SM 6.6 pur Go) sur le vrai pilote D3D12 Windows !
	vs := NewShader(StageVS)
	vs.Outputs = []SigElement{
		{Name: "SV_Position", Index: 0, Kind: 3, Comp: 9, Interp: 4, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
	}
	vs.StoreOutputF32(vs.Entry, 0, vs.M.I32(0), 0, vs.M.F32(0))
	vs.StoreOutputF32(vs.Entry, 0, vs.M.I32(0), 1, vs.M.F32(0))
	vs.StoreOutputF32(vs.Entry, 0, vs.M.I32(0), 2, vs.M.F32(0))
	vs.StoreOutputF32(vs.Entry, 0, vs.M.I32(0), 3, vs.M.F32(1))
	vs.M.Terminate(vs.Entry, Term{Kind: TermRet})
	vsBC := vs.Finish()

	ps := NewShader(StagePS)
	ps.Outputs = []SigElement{
		{Name: "SV_Target", Index: 0, Kind: 16, Comp: 9, Interp: 0, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
	}
	ps.StoreOutputF32(ps.Entry, 0, ps.M.I32(0), 0, ps.M.F32(1))
	ps.StoreOutputF32(ps.Entry, 0, ps.M.I32(0), 1, ps.M.F32(0))
	ps.StoreOutputF32(ps.Entry, 0, ps.M.I32(0), 2, ps.M.F32(1))
	ps.StoreOutputF32(ps.Entry, 0, ps.M.I32(0), 3, ps.M.F32(1))
	ps.M.Terminate(ps.Entry, Term{Kind: TermRet})
	psBC := ps.Finish()

	type rtBlend struct {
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
		RenderTarget           [8]rtBlend
	}
	type rastDesc struct {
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
	type dsOp struct{ a, b, c, d uint32 }
	type dsDesc struct {
		DepthEnable      int32
		DepthWriteMask   uint32
		DepthFunc        uint32
		StencilEnable    int32
		StencilReadMask  uint8
		StencilWriteMask uint8
		_pad             [2]byte
		FrontFace        dsOp
		BackFace         dsOp
	}
	type ilDesc struct {
		Elements    uintptr
		NumElements uint32
		_pad        uint32
	}
	type gfxPSODesc struct {
		RootSignature         uintptr
		VS, PS, DS, HS, GS    bytecode
		SO                    [32]byte
		BlendState            blendDesc
		SampleMask            uint32
		RasterizerState       rastDesc
		DepthStencilState     dsDesc
		InputLayout           ilDesc
		IBStripCutValue       uint32
		PrimitiveTopologyType uint32
		NumRenderTargets      uint32
		RTVFormats            [8]uint32
		DSVFormat             uint32
		SampleCount           uint32
		SampleQuality         uint32
		NodeMask              uint32
		_pad0                 uint32
		CachedPSO             bytecode
		Flags                 uint32
		_pad1                 uint32
	}
	gfxDesc := gfxPSODesc{
		RootSignature: rootSig,
		VS:            bytecode{Ptr: uintptr(unsafe.Pointer(&vsBC[0])), Len: uintptr(len(vsBC))},
		PS:            bytecode{Ptr: uintptr(unsafe.Pointer(&psBC[0])), Len: uintptr(len(psBC))},
		SampleMask:    0xFFFFFFFF,
		RasterizerState: rastDesc{
			FillMode: 3, CullMode: 1, DepthClipEnable: 1,
		},
		DepthStencilState: dsDesc{DepthFunc: 8},
		PrimitiveTopologyType: 3,
		NumRenderTargets:      1,
		SampleCount:           1,
	}
	gfxDesc.BlendState.RenderTarget[0] = rtBlend{
		SrcBlend: 2, DestBlend: 1, BlendOp: 1,
		SrcBlendAlpha: 2, DestBlendAlpha: 1, BlendOpAlpha: 1,
		RenderTargetWriteMask: 0x0F,
	}
	gfxDesc.RTVFormats[0] = 28 // R8G8B8A8_UNORM
	var gfxPSO uintptr
	hr = comCallTest(dev, 10, uintptr(unsafe.Pointer(&gfxDesc)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&gfxPSO)))
	if int32(hr) < 0 || gfxPSO == 0 {
		t.Fatalf("CreateGraphicsPipelineState(DXIL SM 6.6 VS+PS) rejeté par le pilote D3D12 (hr=0x%08X)", uint32(hr))
	}
	defer comCallTest(gfxPSO, 2)
	t.Logf("SUCCÈS MATÉRIEL D3D12 : Graphics PSO DXIL SM 6.6 VS+PS accepté (vs=%d, ps=%d, pso=0x%X)", len(vsBC), len(psBC), gfxPSO)

	// 3. Test Compute Shader SM 6.6 avec boucle CFG + nœud Phi (back-edge) + LDS + Barrier !
	loopCS := NewShader(StageCS)
	loopCS.Threads = [3]uint32{64, 1, 1}
	m := loopCS.M
	entry := loopCS.Entry
	hdr := m.NewBlock()
	body := m.NewBlock()
	exit := m.NewBlock()

	tidL := loopCS.ThreadID(entry, 0)
	uavH := loopCS.CreateHandleFromHeap(entry, m.I32(0), false, false, 11|0x1000, 0)
	lds, ldsTy := loopCS.DeclareLDS("lds", 64)
	m.Terminate(entry, Term{Kind: TermBr, True: hdr})

	idxPhi := m.Phi(hdr, loopCS.T.I32)
	accPhi := m.Phi(hdr, loopCS.T.I32)
	cond := m.Cmp(hdr, PredULTI, idxPhi, m.I32(8))
	m.Terminate(hdr, Term{Kind: TermCondBr, Cond: cond, True: body, False: exit})

	nextIdx := m.Bin(body, BinAdd, idxPhi, m.I32(1))
	nextAcc := m.Bin(body, BinAdd, accPhi, tidL)
	m.Terminate(body, Term{Kind: TermBr, True: hdr})

	m.SetPhi(idxPhi, []PhiIncoming{{Val: m.I32(0), Block: entry}, {Val: nextIdx, Block: body}})
	m.SetPhi(accPhi, []PhiIncoming{{Val: m.I32(0), Block: entry}, {Val: nextAcc, Block: body}})

	ldsPtr := m.Gep(exit, ldsTy, lds, m.I32(0), m.Bin(exit, BinAnd, tidL, m.I32(63)))
	m.Store(exit, ldsPtr, accPhi)
	loopCS.Barrier(exit, 3)
	loaded := m.Load(exit, ldsPtr)
	loopCS.RawBufferStoreI32(exit, uavH, m.Bin(exit, BinShl, tidL, m.I32(2)), loaded, m.Undef(loopCS.T.I32), m.Undef(loopCS.T.I32), m.Undef(loopCS.T.I32), 1)
	m.Terminate(exit, Term{Kind: TermRet})
	loopBC := loopCS.Finish()

	loopDesc := computePSODesc{
		RootSignature: rootSig,
		CS:            bytecode{Ptr: uintptr(unsafe.Pointer(&loopBC[0])), Len: uintptr(len(loopBC))},
	}
	var loopPSO uintptr
	hr = comCallTest(dev, 11, uintptr(unsafe.Pointer(&loopDesc)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&loopPSO)))
	if int32(hr) < 0 || loopPSO == 0 {
		t.Fatalf("CreateComputePipelineState(DXIL SM 6.6 Loop+Phi+LDS+Barrier) rejeté par le pilote D3D12 (hr=0x%08X, len=%d)", uint32(hr), len(loopBC))
	}
	defer comCallTest(loopPSO, 2)
	t.Logf("SUCCÈS MATÉRIEL D3D12 : Compute PSO DXIL SM 6.6 Loop+Phi+LDS+Barrier accepté (len=%d, pso=0x%X)", len(loopBC), loopPSO)

	// 4. Test Mesh Shader PSO SM 6.6 (ms_6_6 + ps_6_6) via ID3D12Device2::CreatePipelineState !
	// IID_ID3D12Device2 = {30baa41e-b15b-475c-a0bb-1af5c5b64328}
	iidDev2 := [16]byte{0x1e, 0xa4, 0xba, 0x30, 0x5b, 0xb1, 0x5c, 0x47, 0xa0, 0xbb, 0x1a, 0xf5, 0xc5, 0xb6, 0x43, 0x28}
	var dev2 uintptr
	hr = comCallTest(dev, 0, uintptr(unsafe.Pointer(&iidDev2[0])), uintptr(unsafe.Pointer(&dev2)))
	if int32(hr) >= 0 && dev2 != 0 {
		defer comCallTest(dev2, 2)
		ms := NewShader(StageMS)
		ms.Threads = [3]uint32{64, 1, 1}
		ms.Mesh = &MeshInfo{MaxVertices: 64, MaxPrimitives: 64, Topology: 2}
		ms.Outputs = []SigElement{
			{Name: "SV_Position", Index: 0, Kind: 3, Comp: 9, Interp: 4, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
		}
		tidM := ms.ThreadIDInGroup(ms.Entry, 0)
		ms.SetMeshOutputCounts(ms.Entry, ms.M.I32(3), ms.M.I32(1))
		ms.StoreVertexOutput(ms.Entry, 0, ms.M.I32(0), 0, ms.M.F32(0), tidM)
		ms.StoreVertexOutput(ms.Entry, 0, ms.M.I32(0), 1, ms.M.F32(0), tidM)
		ms.StoreVertexOutput(ms.Entry, 0, ms.M.I32(0), 2, ms.M.F32(0), tidM)
		ms.StoreVertexOutput(ms.Entry, 0, ms.M.I32(0), 3, ms.M.F32(1), tidM)
		ms.EmitIndices(ms.Entry, ms.M.I32(0), ms.M.I32(0), ms.M.I32(1), ms.M.I32(2))
		ms.M.Terminate(ms.Entry, Term{Kind: TermRet})
		msBC := ms.Finish()

		// Stream PC D3D12 : subobject type (u32 + pad u32) aligné 8 octets :
		// 0=ROOT_SIG, 25=MS (PC!), 2=PS, 15=RTV_FORMATS, 17=SAMPLE_DESC
		type subRS struct {
			Typ uint32
			Pad uint32
			RS  uintptr
		}
		type subBC struct {
			Typ uint32
			Pad uint32
			BC  bytecode
		}
		type subBlend struct {
			Typ   uint32
			Blend blendDesc
			Pad   uint32
		}
		type subRast struct {
			Typ  uint32
			Rast rastDesc
		}
		type subDS struct {
			Typ uint32
			DS  dsDesc
		}
		type subRTVs struct {
			Typ     uint32
			Formats [8]uint32
			Num     uint32
		}
		type subDSVFmt struct {
			Typ uint32
			Fmt uint32
		}
		type subSample struct {
			Typ     uint32
			Count   uint32
			Quality uint32
			Pad     uint32
		}
		type meshStream struct {
			RS   subRS
			MS   subBC
			PS   subBC
			Bld  subBlend
			Rast subRast
			DS   subDS
			RTV  subRTVs
			DSV  subDSVFmt
			Smp  subSample
		}
		var bDesc blendDesc
		bDesc.RenderTarget[0] = rtBlend{
			SrcBlend: 2, DestBlend: 1, BlendOp: 1,
			SrcBlendAlpha: 2, DestBlendAlpha: 1, BlendOpAlpha: 1,
			RenderTargetWriteMask: 0x0F,
		}
		stream := meshStream{
			RS:   subRS{Typ: 0, RS: rootSig},
			MS:   subBC{Typ: 25, BC: bytecode{Ptr: uintptr(unsafe.Pointer(&msBC[0])), Len: uintptr(len(msBC))}},
			PS:   subBC{Typ: 2, BC: bytecode{Ptr: uintptr(unsafe.Pointer(&psBC[0])), Len: uintptr(len(psBC))}},
			Bld:  subBlend{Typ: 8, Blend: bDesc},
			Rast: subRast{Typ: 10, Rast: rastDesc{FillMode: 3, CullMode: 1, DepthClipEnable: 1}},
			DS:   subDS{Typ: 11, DS: dsDesc{DepthFunc: 8}},
			RTV:  subRTVs{Typ: 15, Formats: [8]uint32{28}, Num: 1},
			DSV:  subDSVFmt{Typ: 16, Fmt: 0},
			Smp:  subSample{Typ: 17, Count: 1},
		}
		type streamDesc struct {
			Size uintptr
			Ptr  uintptr
		}
		sd := streamDesc{Size: unsafe.Sizeof(stream), Ptr: uintptr(unsafe.Pointer(&stream))}
		var meshPSO uintptr
		// ID3D12Device2::CreatePipelineState = slot 47
		hr = comCallTest(dev2, 47, uintptr(unsafe.Pointer(&sd)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&meshPSO)))
		if int32(hr) < 0 || meshPSO == 0 {
			t.Fatalf("CreatePipelineState(DXIL SM 6.6 MS+PS) rejeté par le pilote D3D12 (hr=0x%08X, ms=%d, ps=%d)", uint32(hr), len(msBC), len(psBC))
		}
		defer comCallTest(meshPSO, 2)
		t.Logf("SUCCÈS MATÉRIEL D3D12 : Mesh PSO DXIL SM 6.6 MS+PS accepté (ms=%d, ps=%d, pso=0x%X)", len(msBC), len(psBC), meshPSO)

		// 4b. Test Mesh Shader depth-only (MS seul sans PS, DSV=D32_FLOAT) !
		streamDepth := stream
		streamDepth.PS = subBC{Typ: 2}
		streamDepth.RTV = subRTVs{Typ: 15, Num: 0}
		streamDepth.DSV = subDSVFmt{Typ: 16, Fmt: 40}
		streamDepth.DS = subDS{Typ: 11, DS: dsDesc{DepthEnable: 1, DepthWriteMask: 1, DepthFunc: 8}}
		sdDepth := streamDesc{Size: unsafe.Sizeof(streamDepth), Ptr: uintptr(unsafe.Pointer(&streamDepth))}
		var meshDepthPSO uintptr
		hr = comCallTest(dev2, 47, uintptr(unsafe.Pointer(&sdDepth)), uintptr(unsafe.Pointer(&iidPSO[0])), uintptr(unsafe.Pointer(&meshDepthPSO)))
		if int32(hr) < 0 || meshDepthPSO == 0 {
			t.Fatalf("CreatePipelineState(DXIL SM 6.6 MS depth-only) rejeté par le pilote D3D12 (hr=0x%08X, ms=%d)", uint32(hr), len(msBC))
		}
		defer comCallTest(meshDepthPSO, 2)
		t.Logf("SUCCÈS MATÉRIEL D3D12 : Mesh PSO DXIL SM 6.6 MS depth-only accepté (ms=%d, pso=0x%X)", len(msBC), meshDepthPSO)
	}
}
