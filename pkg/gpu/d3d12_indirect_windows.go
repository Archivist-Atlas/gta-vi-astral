//go:build windows

package gpu

import (
	"fmt"
	"log/slog"
	"unsafe"
)

// IID_ID3D12CommandSignature = {c36a797c-ec80-4f0a-8985-a7b2475082d1}
var guidID3D12CommandSignature = [16]byte{
	0x7c, 0x79, 0x6a, 0xc3, 0x80, 0xec, 0x0a, 0x4f,
	0x89, 0x85, 0xa7, 0xb2, 0x47, 0x50, 0x82, 0xd1,
}

// d3d12IndirectArgumentDesc correspond à D3D12_INDIRECT_ARGUMENT_DESC (16 octets sur x64).
type d3d12IndirectArgumentDesc struct {
	Type uint32 // 2=DISPATCH, 10=DISPATCH_MESH
	_pad [3]uint32
}

// d3d12CommandSignatureDesc correspond à D3D12_COMMAND_SIGNATURE_DESC (24 octets sur x64).
type d3d12CommandSignatureDesc struct {
	ByteStride       uint32
	NumArgumentDescs uint32
	ArgumentDescs    uintptr
	NodeMask         uint32
	_pad             uint32
}

// initIndirectPipeline initialise les CommandSignatures D3D12 matérielles (DISPATCH et DISPATCH_MESH),
// le scratch buffer VRAM DEFAULT (4 KiB) et le mini Compute Shader de clamping (anti-TDR)
// afin que ExecuteIndirect lise directement les comptes calculés en VRAM par les Compute Shaders de culling.
func (h *HostD3D12) initIndirectPipeline() {
	if h.Device == 0 || h.ComputeRootSig == 0 {
		return
	}
	createSig := func(argType uint32) uintptr {
		arg := d3d12IndirectArgumentDesc{Type: argType}
		desc := d3d12CommandSignatureDesc{
			ByteStride:       12,
			NumArgumentDescs: 1,
			ArgumentDescs:    uintptr(unsafe.Pointer(&arg)),
		}
		var sig uintptr
		// ID3D12Device::CreateCommandSignature = slot 41
		hr := comCall(h.Device, 41,
			uintptr(unsafe.Pointer(&desc)),
			0, // pRootSignature = NULL (requis pour DISPATCH / DISPATCH_MESH sans root constants)
			uintptr(unsafe.Pointer(&guidID3D12CommandSignature[0])),
			uintptr(unsafe.Pointer(&sig)),
		)
		if int32(hr) < 0 {
			slog.Warn("Host D3D12 CreateCommandSignature échoué", "argType", argType, "hr", fmt.Sprintf("0x%08X", uint32(hr)))
			return 0
		}
		return sig
	}
	h.CmdSigDispatch = createSig(2)      // D3D12_INDIRECT_ARGUMENT_TYPE_DISPATCH
	h.CmdSigDispatchMesh = createSig(10) // D3D12_INDIRECT_ARGUMENT_TYPE_DISPATCH_MESH

	heapDef := d3d12HeapProperties{Type: 1 /* DEFAULT */, CreationNodeMask: 1, VisibleNodeMask: 1}
	scratchDesc := d3d12ResourceDesc{
		Dimension:        1, // BUFFER
		Width:            65536, // 4 096 slots x 16 octets (batch ExecuteIndirect Mesh sans barrières par draw !)
		Height:           1,
		DepthOrArraySize: 1,
		MipLevels:        1,
		SampleCount:      1,
		Layout:           1,   // ROW_MAJOR
		Flags:            0x4, // ALLOW_UNORDERED_ACCESS
	}
	var scratch uintptr
	if int32(comCall(h.Device, 27,
		uintptr(unsafe.Pointer(&heapDef)), 0,
		uintptr(unsafe.Pointer(&scratchDesc)),
		0x200, // D3D12_RESOURCE_STATE_INDIRECT_ARGUMENT
		0,
		uintptr(unsafe.Pointer(&guidID3D12Resource[0])),
		uintptr(unsafe.Pointer(&scratch)),
	)) >= 0 && scratch != 0 {
		h.IndirectScratchBuf = scratch
		h.IndirectScratchGPU = uint64(comCall(scratch, 11))
	}

	const clampHLSL = `
RWByteAddressBuffer Args : register(u0);
[numthreads(64, 1, 1)]
void CSMain(uint3 tid : SV_DispatchThreadID) {
    if (tid.x >= 4096u) return;
    uint off = tid.x * 16u;
    uint3 g = Args.Load3(off);
    if (g.x == 0u || g.y == 0u || g.z == 0u || g.x > 65536u || g.y > 4096u || g.z > 64u) {
        Args.Store3(off, uint3(0u, 0u, 0u));
        return;
    }
    g.x = min(g.x, 512u);
    g.y = min(g.y, 128u);
    g.z = min(g.z, 8u);
    uint prod = g.x * g.y;
    if (prod > 4096u) {
        g.y = max(1u, 4096u / g.x);
        g.z = 1u;
    } else if (prod * g.z > 4096u) {
        g.z = max(1u, 4096u / prod);
    }
    Args.Store3(off, g);
}
`
	if pso, err := h.CompileComputePSO(clampHLSL, "CSMain"); err == nil && pso != 0 {
		h.IndirectClampPSO = pso
	}
	if h.CmdSigDispatchMesh != 0 && h.IndirectScratchBuf != 0 && h.IndirectClampPSO != 0 {
		slog.Info("Host D3D12 ExecuteIndirect GPU-driven prêt (DISPATCH + DISPATCH_MESH + ClampCS)",
			"sigDispatch", fmt.Sprintf("0x%X", h.CmdSigDispatch),
			"sigMesh", fmt.Sprintf("0x%X", h.CmdSigDispatchMesh))
	}
}

// prepareIndirectArgsFromPagePool copie 12 octets depuis h.PagePoolBuf (VRAM DEFAULT) vers
// h.IndirectScratchBuf, applique le clamp anti-TDR sur GPU via IndirectClampPSO, puis transitionne
// h.IndirectScratchBuf en INDIRECT_ARGUMENT (0x200). Retourne true si prêt pour ExecuteIndirect.
// Après cet appel, le caller doit restaurer la RootSignature (Compute ou Graphics) et le PSO actif.
func (h *HostD3D12) prepareIndirectArgsFromPagePool(argVA uint64) bool {
	if h.PagePoolBuf == 0 || h.IndirectScratchBuf == 0 || h.IndirectClampPSO == 0 || h.ComputeRootSig == 0 {
		return false
	}
	pageKey := argVA >> 16
	pageOff := argVA & (pageTablePageSize - 1)
	if pageOff+12 > pageTablePageSize {
		return false
	}
	entry, ok := h.PageBufs[pageKey]
	if !ok || entry == nil || !entry.mapped {
		return false
	}
	srcOff := entry.poolOff + pageOff

	// 1. Transitions : PagePoolBuf -> COPY_SOURCE (0x800), IndirectScratchBuf -> COPY_DEST (0x400)
	prevPoolState := h.PagePoolState
	bars1 := [2]d3d12ResourceBarrier{
		{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: prevPoolState, StateAfter: 0x800 /* COPY_SOURCE */},
		{Resource: h.IndirectScratchBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x200 /* INDIRECT_ARGUMENT */, StateAfter: 0x400 /* COPY_DEST */},
	}
	_ = comCall(h.CmdList, 26, 2, uintptr(unsafe.Pointer(&bars1[0])))
	// 2. CopyBufferRegion(IndirectScratchBuf, 0, PagePoolBuf, srcOff, 12)
	_ = comCall(h.CmdList, 15, h.IndirectScratchBuf, 0, h.PagePoolBuf, uintptr(srcOff), 12)
	// 3. Transitions : PagePoolBuf -> prevPoolState, IndirectScratchBuf -> UNORDERED_ACCESS (0x8)
	bars2 := [2]d3d12ResourceBarrier{
		{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x800, StateAfter: prevPoolState},
		{Resource: h.IndirectScratchBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x400, StateAfter: 0x8 /* UNORDERED_ACCESS */},
	}
	_ = comCall(h.CmdList, 26, 2, uintptr(unsafe.Pointer(&bars2[0])))
	// 4. Clamp anti-TDR sur GPU : (min(x,1024), min(y,1024), min(z,64))
	_ = comCall(h.CmdList, 29, h.ComputeRootSig)                 // SetComputeRootSignature
	_ = comCall(h.CmdList, 41, 1, uintptr(h.IndirectScratchGPU)) // SetComputeRootUnorderedAccessView(param=1, u0)
	_ = comCall(h.CmdList, 25, h.IndirectClampPSO)               // SetPipelineState
	_ = comCall(h.CmdList, 14, 1, 1, 1)                          // Dispatch(1, 1, 1)
	// 5. Transition IndirectScratchBuf -> INDIRECT_ARGUMENT (0x200)
	br3 := d3d12ResourceBarrier{Resource: h.IndirectScratchBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x8, StateAfter: 0x200 /* INDIRECT_ARGUMENT */}
	_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br3)))
	return true
}

// prepareMeshIndirectBatch copie et clampe en UN SEUL batch GPU (1 seul Dispatch ClampCS + 5 barrières au total
// au lieu de 3 400×5 barrières !) tous les IndirectArgVA des Mesh Shaders consécutifs jusqu'au prochain Compute.
// Retourne une map [idxPass -> byteOffset dans h.IndirectScratchBuf] pour ExecuteIndirect direct sans aucune barrière.
func (h *HostD3D12) prepareMeshIndirectBatch(draws []HostDrawPass, startIdx int) map[int]uint64 {
	if h.PagePoolBuf == 0 || h.IndirectScratchBuf == 0 || h.IndirectClampPSO == 0 || h.ComputeRootSig == 0 {
		return nil
	}
	type item struct {
		idx     int
		srcOff  uint64
		dstSlot uint32
	}
	var items []item
	nextSlot := uint32(1) // Slot 0 réservé à prepareIndirectArgsFromPagePool (Compute)
	for i := startIdx; i < len(draws) && nextSlot < 4096; i++ {
		d := draws[i]
		if d.IsCompute {
			break // S'arrête au prochain Compute qui pourrait modifier PagePoolBuf
		}
		if !d.IsMesh || d.HostPSO == 0 || d.IndirectArgVA == 0 {
			continue
		}
		pageKey := d.IndirectArgVA >> 16
		pageOff := d.IndirectArgVA & (pageTablePageSize - 1)
		if pageOff+12 > pageTablePageSize {
			continue
		}
		entry, ok := h.PageBufs[pageKey]
		if !ok || entry == nil || !entry.mapped {
			continue
		}
		items = append(items, item{idx: i, srcOff: entry.poolOff + pageOff, dstSlot: nextSlot})
		nextSlot++
	}
	if len(items) == 0 {
		return nil
	}
	prevPoolState := h.PagePoolState
	bars1 := [2]d3d12ResourceBarrier{
		{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: prevPoolState, StateAfter: 0x800 /* COPY_SOURCE */},
		{Resource: h.IndirectScratchBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x200 /* INDIRECT_ARGUMENT */, StateAfter: 0x400 /* COPY_DEST */},
	}
	_ = comCall(h.CmdList, 26, 2, uintptr(unsafe.Pointer(&bars1[0])))
	for _, it := range items {
		_ = comCall(h.CmdList, 15, h.IndirectScratchBuf, uintptr(uint64(it.dstSlot)*16), h.PagePoolBuf, uintptr(it.srcOff), 12)
	}
	bars2 := [2]d3d12ResourceBarrier{
		{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x800, StateAfter: prevPoolState},
		{Resource: h.IndirectScratchBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x400, StateAfter: 0x8 /* UNORDERED_ACCESS */},
	}
	_ = comCall(h.CmdList, 26, 2, uintptr(unsafe.Pointer(&bars2[0])))
	_ = comCall(h.CmdList, 29, h.ComputeRootSig)
	_ = comCall(h.CmdList, 41, 1, uintptr(h.IndirectScratchGPU))
	_ = comCall(h.CmdList, 25, h.IndirectClampPSO)
	groups := (nextSlot + 63) / 64
	_ = comCall(h.CmdList, 14, uintptr(groups), 1, 1)
	br3 := d3d12ResourceBarrier{Resource: h.IndirectScratchBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x8, StateAfter: 0x200 /* INDIRECT_ARGUMENT */}
	_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br3)))

	res := make(map[int]uint64, len(items))
	for _, it := range items {
		res[it.idx] = uint64(it.dstSlot) * 16
	}
	return res
}
