//go:build windows

package gpu

import (
	"testing"
	"unsafe"
)

func TestBindlessCreateViewsOnWindowsD3D12(t *testing.T) {
	if err := procD3D12CreateDevice.Find(); err != nil {
		t.Skipf("d3d12.dll indisponible: %v", err)
	}
	var dev uintptr
	hr, _, _ := procD3D12CreateDevice.Call(0, 0xc000, uintptr(unsafe.Pointer(&guidID3D12Device[0])), uintptr(unsafe.Pointer(&dev)))
	if int32(hr) < 0 || dev == 0 {
		t.Skipf("D3D12CreateDevice échoué (0x%08X)", uint32(hr))
	}
	defer comCall(dev, 2)

	h := &HostD3D12{Device: dev}
	srvHeapDesc := d3d12DescriptorHeapDesc{Type: 0, NumDescriptors: TotalSRVHeapSlots, Flags: 1}
	hr = comCall(dev, 14, uintptr(unsafe.Pointer(&srvHeapDesc)), uintptr(unsafe.Pointer(&guidID3D12DescriptorHeap[0])), uintptr(unsafe.Pointer(&h.SRVHeap)))
	if int32(hr) < 0 || h.SRVHeap == 0 {
		t.Fatalf("CreateDescriptorHeap échoué: 0x%08X", uint32(hr))
	}
	defer comCall(h.SRVHeap, 2)
	var cpuStart, gpuStart uintptr
	retCPU := comCall(h.SRVHeap, 9, uintptr(unsafe.Pointer(&cpuStart)))
	if cpuStart == 0 {
		cpuStart = retCPU
	}
	retGPU := comCall(h.SRVHeap, 10, uintptr(unsafe.Pointer(&gpuStart)))
	if gpuStart == 0 {
		gpuStart = retGPU
	}
	h.SRVCPUStart = cpuStart
	h.SRVGPUStart = gpuStart
	h.SRVStride = comCall(dev, 15, 0)
	t.Logf("SRVHeap cpu=0x%X gpu=0x%X stride=%d removed=0x%08X", cpuStart, gpuStart, h.SRVStride, uint32(comCall(dev, 37)))

	// 1. Null SRV à DefaultNullSRVSlot
	nullDesc := d3d12SRVDesc{Format: 28, ViewDimension: 4, Shader4ComponentMapping: 0x1688, MipLevels: 1}
	_ = comCall(dev, 18, 0, uintptr(unsafe.Pointer(&nullDesc)), cpuStart+uintptr(DefaultNullSRVSlot)*h.SRVStride)
	if r := uint32(comCall(dev, 37)); r != 0 {
		t.Fatalf("après NullSRV: DeviceRemoved=0x%08X", r)
	}

	// 2. BindlessBuf (UPLOAD 64 MiB) + Raw Buffer SRV
	h.BindlessBuf, h.BindlessBufPtr, h.BindlessBufGPU = h.createUploadBuffer(bindlessBufCap)
	if h.BindlessBuf == 0 {
		t.Fatalf("createUploadBuffer échoué")
	}
	defer comCall(h.BindlessBuf, 2)
	if r := uint32(comCall(dev, 37)); r != 0 {
		t.Fatalf("après createUploadBuffer: DeviceRemoved=0x%08X", r)
	}
	bufSRV := d3d12BufferSRVDesc{
		Format:                  39, // DXGI_FORMAT_R32_TYPELESS
		ViewDimension:           1,
		Shader4ComponentMapping: 0x1688,
		FirstElement:            0,
		NumElements:             64,
		Flags:                   1,
	}
	_ = comCall(dev, 18, h.BindlessBuf, uintptr(unsafe.Pointer(&bufSRV)), cpuStart)
	if r := uint32(comCall(dev, 37)); r != 0 {
		t.Fatalf("après CreateShaderResourceView(BufferRAW): DeviceRemoved=0x%08X", r)
	}

	// 3. ComputeUAVBuf (DEFAULT 1 MiB) + Raw Buffer UAV
	heapProps := d3d12HeapProperties{Type: 1, CreationNodeMask: 1, VisibleNodeMask: 1}
	bufDesc := d3d12ResourceDesc{Dimension: 1, Width: 1 << 20, Height: 1, DepthOrArraySize: 1, MipLevels: 1, SampleCount: 1, Layout: 1, Flags: 0x4}
	hr = comCall(dev, 27, uintptr(unsafe.Pointer(&heapProps)), 0, uintptr(unsafe.Pointer(&bufDesc)), 0x8, 0, uintptr(unsafe.Pointer(&guidID3D12Resource[0])), uintptr(unsafe.Pointer(&h.ComputeUAVBuf)))
	if int32(hr) < 0 || h.ComputeUAVBuf == 0 {
		t.Fatalf("CreateCommittedResource(UAV) échoué: 0x%08X", uint32(hr))
	}
	defer comCall(h.ComputeUAVBuf, 2)
	uav := d3d12BufferUAVDesc{Format: 39, ViewDimension: 1, FirstElement: 0, NumElements: (1 << 20) / 4, Flags: 1}
	_ = comCall(dev, 19, h.ComputeUAVBuf, 0, uintptr(unsafe.Pointer(&uav)), cpuStart+h.SRVStride)
	if r := uint32(comCall(dev, 37)); r != 0 {
		t.Fatalf("après CreateUnorderedAccessView(BufferRAW): DeviceRemoved=0x%08X", r)
	}
	t.Logf("SUCCÈS MATÉRIEL D3D12 : Bindless BufferRAW SRV + BufferRAW UAV + NullSRV OK (removed=0x0)")
}
