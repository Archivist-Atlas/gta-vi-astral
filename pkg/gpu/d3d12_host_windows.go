//go:build windows

package gpu

import (
	"fmt"
	"image"
	"image/png"
	"log/slog"
	"math"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	modD3D12Host           = syscall.NewLazyDLL("d3d12.dll")
	modDXGIHost            = syscall.NewLazyDLL("dxgi.dll")
	modK32Host             = syscall.NewLazyDLL("kernel32.dll")
	procD3D12CreateDevice  = modD3D12Host.NewProc("D3D12CreateDevice")
	procD3D12GetDebugIface = modD3D12Host.NewProc("D3D12GetDebugInterface")
	procCreateDXGIFactory2 = modDXGIHost.NewProc("CreateDXGIFactory2")
	procCreateEventW       = modK32Host.NewProc("CreateEventW")
	procWaitForSingleObj   = modK32Host.NewProc("WaitForSingleObject")
	procVirtualAllocHost   = modK32Host.NewProc("VirtualAlloc")

	clearDSVTrampOnce sync.Once
	clearDSVTrampPtr  uintptr

	// IID_ID3D12Debug = {344488b7-6846-474b-b989-f027448245e0}
	guidID3D12Debug = [16]byte{
		0xb7, 0x88, 0x44, 0x34, 0x46, 0x68, 0x4b, 0x47,
		0xb9, 0x89, 0xf0, 0x27, 0x44, 0x82, 0x45, 0xe0,
	}
	// IID_ID3D12InfoQueue = {0742a90b-c387-483f-b946-30a7e4e61458}
	guidID3D12InfoQueue = [16]byte{
		0x0b, 0xa9, 0x42, 0x07, 0x87, 0xc3, 0x3f, 0x48,
		0xb9, 0x46, 0x30, 0xa7, 0xe4, 0xe6, 0x14, 0x58,
	}

	// IID_ID3D12Device = {189819f1-1db6-4b57-be54-1821339b85f7}
	guidID3D12Device = [16]byte{
		0xf1, 0x19, 0x98, 0x18, 0xb6, 0x1d, 0x57, 0x4b,
		0xbe, 0x54, 0x18, 0x21, 0x33, 0x9b, 0x85, 0xf7,
	}
	// IID_ID3D12CommandQueue = {0ec870a6-5d7e-4c22-8cfc-5baae07616ed}
	guidID3D12CommandQueue = [16]byte{
		0xa6, 0x70, 0xc8, 0x0e, 0x7e, 0x5d, 0x22, 0x4c,
		0x8c, 0xfc, 0x5b, 0xaa, 0xe0, 0x76, 0x16, 0xed,
	}
	// IID_ID3D12CommandAllocator = {6102dee4-af59-4b09-b999-b44d73f09b24}
	guidID3D12CommandAllocator = [16]byte{
		0xe4, 0xde, 0x02, 0x61, 0x59, 0xaf, 0x09, 0x4b,
		0xb9, 0x99, 0xb4, 0x4d, 0x73, 0xf0, 0x9b, 0x24,
	}
	// IID_ID3D12GraphicsCommandList = {5b160d0f-ac1b-4185-8ba8-b3ae42a5a455}
	guidID3D12GraphicsCommandList = [16]byte{
		0x0f, 0x0d, 0x16, 0x5b, 0x1b, 0xac, 0x85, 0x41,
		0x8b, 0xa8, 0xb3, 0xae, 0x42, 0xa5, 0xa4, 0x55,
	}
	// IID_ID3D12DescriptorHeap = {8efb471d-616c-4f49-90f7-127bb763fa51}
	guidID3D12DescriptorHeap = [16]byte{
		0x1d, 0x47, 0xfb, 0x8e, 0x6c, 0x61, 0x49, 0x4f,
		0x90, 0xf7, 0x12, 0x7b, 0xb7, 0x63, 0xfa, 0x51,
	}
	// IID_ID3D12Resource = {696442be-a72e-4059-bc79-5b5c98040fad}
	guidID3D12Resource = [16]byte{
		0xbe, 0x42, 0x64, 0x69, 0x2e, 0xa7, 0x59, 0x40,
		0xbc, 0x79, 0x5b, 0x5c, 0x98, 0x04, 0x0f, 0xad,
	}
	// IID_ID3D12Fence = {0a753dcf-c4d8-4b91-adf6-be5a60d95a76}
	guidID3D12Fence = [16]byte{
		0xcf, 0x3d, 0x75, 0x0a, 0xd8, 0xc4, 0x91, 0x4b,
		0xad, 0xf6, 0xbe, 0x5a, 0x60, 0xd9, 0x5a, 0x76,
	}
	// IID_IDXGIFactory4 = {1bc6ea02-ef36-464f-bf0c-21ca39e5168a}
	guidIDXGIFactory4 = [16]byte{
		0x02, 0xea, 0xc6, 0x1b, 0x36, 0xef, 0x4f, 0x46,
		0xbf, 0x0c, 0x21, 0xca, 0x39, 0xe5, 0x16, 0x8a,
	}
	// IID_IDXGISwapChain3 = {94d99bdb-f1f8-4ab0-b236-7da0170edab1}
	guidIDXGISwapChain3 = [16]byte{
		0xdb, 0x9b, 0xd9, 0x94, 0xf8, 0xf1, 0xb0, 0x4a,
		0xb2, 0x36, 0x7d, 0xa0, 0x17, 0x0e, 0xda, 0xb1,
	}
	// IID_ID3D12Device2 = {30baa41e-b15b-475c-a0bb-1af5c5b64328}
	guidID3D12Device2 = [16]byte{
		0x1e, 0xa4, 0xba, 0x30, 0x5b, 0xb1, 0x5c, 0x47,
		0xa0, 0xbb, 0x1a, 0xf5, 0xc5, 0xb6, 0x43, 0x28,
	}
	// IID_ID3D12GraphicsCommandList6 = {c3827890-e548-4cfa-96cf-5689a9370f80}
	guidID3D12GraphicsCommandList6 = [16]byte{
		0x90, 0x78, 0x82, 0xc3, 0x48, 0xe5, 0xfa, 0x4c,
		0x96, 0xcf, 0x56, 0x89, 0xa9, 0x37, 0x0f, 0x80,
	}
)

// HostD3D12 encapsule un vrai ID3D12Device Windows, une CommandQueue directe,
// une SwapChain DXGI3 double-buffering, un heap RTV, une command list de présentation
// et un fence de synchronisation CPU/GPU.
type HostD3D12 struct {
	mu                 sync.Mutex
	Device             uintptr
	Device2            uintptr
	Queue              uintptr
	Factory            uintptr
	SwapChain          uintptr
	SwapChain3         uintptr
	HWND               uintptr
	Width              uint32
	Height             uint32
	RTVHeap            uintptr
	RTVStart           uintptr
	RTVStride          uintptr
	DSVHeap            uintptr
	DSVCPU             uintptr
	DSVStride          uintptr
	NextDSVSlot        uint32
	DepthTex           uintptr
	DefaultDSV         *hostDSVEntry
	DSVCache           map[uint64]*hostDSVEntry
	DepthByVA          map[uint64]*hostDSVEntry
	BackBuffers        [2]uintptr
	CmdAlloc           uintptr
	CmdList            uintptr
	CmdList6           uintptr
	Fence              uintptr
	FenceEvent         uintptr
	FenceValue         uint64
	UploadBuf          uintptr
	UploadPtr          uintptr
	UploadPitch        uint32
	UploadVB           uintptr
	UploadVBPtr        uintptr
	UploadVBGPU        uint64
	UploadIB           uintptr
	UploadIBPtr        uintptr
	UploadIBGPU        uint64
	UploadCB           uintptr
	UploadCBPtr        uintptr
	UploadCBGPU        uint64
	UploadTex          uintptr
	UploadTexPtr       uintptr
	texUploadOff       uint64
	ReplayRootSig      uintptr
	ReplayPSO          uintptr
	YUVPSO             uintptr
	BlitHDRToBBPSO      uintptr
	BlitHDRToHDRPSO     uintptr
	BlitHDRToHDRBlendPSO uintptr
	DeferredStandinPSO   uintptr
	GammaCompositePSO    uintptr
	ComputeRootSig     uintptr
	ComputeUAVBuf      uintptr
	ComputeUAVGPU      uint64
	CmdSigDispatch     uintptr
	CmdSigDispatchMesh uintptr
	IndirectScratchBuf uintptr
	IndirectScratchGPU uint64
	IndirectClampPSO   uintptr
	SRVHeap            uintptr
	SRVCPUStart        uintptr
	SRVGPUStart        uintptr
	NullSRVGPU         uintptr
	SRVStride          uintptr
	SamplerHeap        uintptr
	BindlessBuf        uintptr
	BindlessBufPtr     uintptr
	BindlessBufGPU     uint64
	bindlessUploadOff  uint64
	bindlessValidBase  uintptr
	bindlessValidBytes uint64
	bindlessScanCursor uint32
	BindlessHashes          []uint64
	PrimaryBindlessHeapBase uint64
	BindlessBufCache   map[bindlessBufKey]bindlessBufVal
	bindlessLogged     bool
	bindless3DLogged   bool
	tableSampleLogged  bool
	PageTableBuf       uintptr
	PageTablePtr       uintptr
	PageTableGPU       uint64
	PagePoolBuf        uintptr
	PagePoolPtr        uintptr
	PagePoolGPU        uint64
	PagePoolOff        uint64
	PagePoolState      uint32
	BindlessUAVVABuf   uintptr
	BindlessUAVVAPtr   uintptr
	BindlessUAVVAGPU   uint64
	PageStageBuf       uintptr
	PageStagePtr       uintptr
	PageNextBlk        uint32
	PageNextView       uint32
	PageFrame          uint64
	PageBufs           map[uint64]*pageBufEntry
	PageUnmapped       []*pageBufEntry
	pageTableLogged    bool
	NextSRVSlot        uint32
	NextRTVSlot        uint32
	TexCache           map[uint64]*hostTexEntry
	RTCache            map[uint64]*hostRTEntry
	PresentVAs         map[uint64]bool
	ReadbackBuf        uintptr
	ReadbackPtr        uintptr
	ReadbackPitch      uint32
	introFrameCount    uint32
	scene3DCount       uint32
	live3DCount        uint32
	world3DCount       uint32
	lastSnap3D         uint32
	pending3DSnap      bool
	pending3DIsLive    bool
	pending3DIsWorld   bool
	introReached       bool
	introLogged        bool
	yuvFrameCount      uint32
	lastYUVTargetVA    uint64
	framesSinceYUV     uint32
	lastPresentAt      time.Time
	splashBuf          []byte
	splashFrame        uint64
	splashPct          float32
	Ready              bool
}

var (
	hostMu       sync.Mutex
	hostInstance *HostD3D12
)

type d3d12CommandQueueDesc struct {
	Type     uint32
	Priority int32
	Flags    uint32
	NodeMask uint32
}

type d3d12DescriptorHeapDesc struct {
	Type           uint32
	NumDescriptors uint32
	Flags          uint32
	NodeMask       uint32
}

type d3d12HeapProperties struct {
	Type                 uint32
	CPUPageProperty      uint32
	MemoryPoolPreference uint32
	CreationNodeMask     uint32
	VisibleNodeMask      uint32
}

type d3d12ResourceDesc struct {
	Dimension        uint32
	_pad0            uint32
	Alignment        uint64
	Width            uint64
	Height           uint32
	DepthOrArraySize uint16
	MipLevels        uint16
	Format           uint32
	SampleCount      uint32
	SampleQuality    uint32
	Layout           uint32
	Flags            uint32
}

type d3d12ResourceBarrier struct {
	Type        uint32
	Flags       uint32
	Resource    uintptr
	Subresource uint32
	StateBefore uint32
	StateAfter  uint32
	_pad        uint32
}

type d3d12TextureCopyLocation struct {
	Resource uintptr
	Type     uint32
	_pad0    uint32
	Offset   uint64 // SubresourceIndex (Type=0) ou Footprint.Offset (Type=1)
	Format   uint32
	Width    uint32
	Height   uint32
	Depth    uint32
	RowPitch uint32
	_pad1    uint32
}

type dxgiSwapChainDesc1 struct {
	Width       uint32
	Height      uint32
	Format      uint32 // DXGI_FORMAT_R8G8B8A8_UNORM = 28
	Stereo      int32
	SampleCount uint32
	SampleQual  uint32
	BufferUsage uint32 // DXGI_USAGE_RENDER_TARGET_OUTPUT = 0x20
	BufferCount uint32
	Scaling     uint32
	SwapEffect  uint32 // DXGI_SWAP_EFFECT_FLIP_DISCARD = 4
	AlphaMode   uint32
	Flags       uint32
}

func comCall(obj uintptr, slot uintptr, args ...uintptr) uintptr {
	vtable := *(*uintptr)(*(*unsafe.Pointer)(unsafe.Pointer(&obj)))
	fn := *(*uintptr)(*(*unsafe.Pointer)(unsafe.Pointer(&vtable)))
	if slot > 0 {
		fnAddr := vtable + slot*8
		fn = *(*uintptr)(*(*unsafe.Pointer)(unsafe.Pointer(&fnAddr)))
	}
	all := make([]uintptr, 0, 1+len(args))
	all = append(all, obj)
	all = append(all, args...)
	r, _, _ := syscall.SyscallN(fn, all...)
	return r
}

// InitHostD3D12 initialise le vrai device D3D12 hôte Windows et attache une SwapChain DXGI3 à hwnd.
func InitHostD3D12(hwnd uintptr, width, height uint32) (*HostD3D12, error) {
	hostMu.Lock()
	defer hostMu.Unlock()
	if hostInstance != nil {
		return hostInstance, nil
	}
	if err := procD3D12CreateDevice.Find(); err != nil {
		return nil, fmt.Errorf("d3d12.dll indisponible : %w", err)
	}
	if err := procCreateDXGIFactory2.Find(); err != nil {
		return nil, fmt.Errorf("dxgi.dll indisponible : %w", err)
	}

	if os.Getenv("ASTRAL_D3D12_DEBUG") == "1" && procD3D12GetDebugIface.Find() == nil {
		var dbg uintptr
		if hrDbg, _, _ := procD3D12GetDebugIface.Call(uintptr(unsafe.Pointer(&guidID3D12Debug[0])), uintptr(unsafe.Pointer(&dbg))); int32(hrDbg) >= 0 && dbg != 0 {
			_ = comCall(dbg, 3) // EnableDebugLayer
			_ = comCall(dbg, 2) // Release
			slog.Info("Host D3D12 Debug Layer activé (ASTRAL_D3D12_DEBUG=1)")
		}
	}

	var device uintptr
	hr, _, _ := procD3D12CreateDevice.Call(
		0,      // adaptateur par défaut
		0xC000, // D3D_FEATURE_LEVEL_12_0
		uintptr(unsafe.Pointer(&guidID3D12Device[0])),
		uintptr(unsafe.Pointer(&device)),
	)
	if int32(hr) < 0 || device == 0 {
		return nil, fmt.Errorf("D3D12CreateDevice échoué (HRESULT 0x%08X)", uint32(hr))
	}

	qDesc := d3d12CommandQueueDesc{Type: 0 /* DIRECT */}
	var queue uintptr
	// ID3D12Device::CreateCommandQueue = slot 8
	hr = comCall(device, 8, uintptr(unsafe.Pointer(&qDesc)), uintptr(unsafe.Pointer(&guidID3D12CommandQueue[0])), uintptr(unsafe.Pointer(&queue)))
	if int32(hr) < 0 || queue == 0 {
		return nil, fmt.Errorf("CreateCommandQueue hôte échoué (HRESULT 0x%08X)", uint32(hr))
	}

	var factory uintptr
	hr, _, _ = procCreateDXGIFactory2.Call(
		0,
		uintptr(unsafe.Pointer(&guidIDXGIFactory4[0])),
		uintptr(unsafe.Pointer(&factory)),
	)
	if int32(hr) < 0 || factory == 0 {
		return nil, fmt.Errorf("CreateDXGIFactory2 échoué (HRESULT 0x%08X)", uint32(hr))
	}

	h := &HostD3D12{
		Device:  device,
		Queue:   queue,
		Factory: factory,
		HWND:    hwnd,
		Width:   width,
		Height:  height,
	}

	if hwnd != 0 {
		scDesc := dxgiSwapChainDesc1{
			Width:       width,
			Height:      height,
			Format:      28, // DXGI_FORMAT_R8G8B8A8_UNORM
			SampleCount: 1,
			BufferUsage: 0x20, // DXGI_USAGE_RENDER_TARGET_OUTPUT
			BufferCount: 2,
			SwapEffect:  4, // DXGI_SWAP_EFFECT_FLIP_DISCARD
		}
		// IDXGIFactory2::CreateSwapChainForHwnd = slot 15
		hr = comCall(factory, 15, queue, hwnd, uintptr(unsafe.Pointer(&scDesc)), 0, 0, uintptr(unsafe.Pointer(&h.SwapChain)))
		if int32(hr) < 0 {
			slog.Warn("CreateSwapChainForHwnd hôte échoué (poursuite sans swapchain)", "hr", fmt.Sprintf("0x%08X", uint32(hr)))
		} else {
			// QueryInterface -> IDXGISwapChain3 (slot 0)
			_ = comCall(h.SwapChain, 0, uintptr(unsafe.Pointer(&guidIDXGISwapChain3[0])), uintptr(unsafe.Pointer(&h.SwapChain3)))
			h.initPresentPipeline()
		}
	}

	hostInstance = h
	slog.Info("Host D3D12 + SwapChain DXGI initialisés",
		"device", fmt.Sprintf("0x%X", device),
		"swapchain", fmt.Sprintf("0x%X", h.SwapChain),
		"presentReady", h.Ready,
	)
	return hostInstance, nil
}

func (h *HostD3D12) initPresentPipeline() {
	if h.Device == 0 || h.SwapChain3 == 0 {
		return
	}
	// 1. Heap RTV (1024 descripteurs : 0..1 = double-buffering SwapChain, 2..1023 = RenderTargets offscreen)
	rtvDesc := d3d12DescriptorHeapDesc{Type: 2 /* RTV */, NumDescriptors: 1024}
	if int32(comCall(h.Device, 14, uintptr(unsafe.Pointer(&rtvDesc)), uintptr(unsafe.Pointer(&guidID3D12DescriptorHeap[0])), uintptr(unsafe.Pointer(&h.RTVHeap)))) < 0 || h.RTVHeap == 0 {
		return
	}
	h.RTVStride = comCall(h.Device, 15, 2 /* RTV */)
	// ID3D12DescriptorHeap::GetCPUDescriptorHandleForHeapStart (MSVC sret dans rdx)
	var rtvStart uintptr
	_ = comCall(h.RTVHeap, 9, uintptr(unsafe.Pointer(&rtvStart)))
	h.RTVStart = rtvStart

	for i := uintptr(0); i < 2; i++ {
		var bb uintptr
		if int32(comCall(h.SwapChain, 9, i, uintptr(unsafe.Pointer(&guidID3D12Resource[0])), uintptr(unsafe.Pointer(&bb)))) < 0 || bb == 0 {
			return
		}
		h.BackBuffers[i] = bb
		// ID3D12Device::CreateRenderTargetView (slot 20)
		_ = comCall(h.Device, 20, bb, 0, h.RTVStart+i*h.RTVStride)
	}

	// 1b. Heap DSV (64 slots pour supporter des DSV par dimension exacte) + Texture Depth/Stencil D32_FLOAT (Reverse-Z RAGE 9)
	dsvHeapDesc := d3d12DescriptorHeapDesc{Type: 3 /* DSV */, NumDescriptors: 64}
	if int32(comCall(h.Device, 14, uintptr(unsafe.Pointer(&dsvHeapDesc)), uintptr(unsafe.Pointer(&guidID3D12DescriptorHeap[0])), uintptr(unsafe.Pointer(&h.DSVHeap)))) >= 0 && h.DSVHeap != 0 {
		var dsvStart uintptr
		retDSV := comCall(h.DSVHeap, 9, uintptr(unsafe.Pointer(&dsvStart)))
		if dsvStart == 0 {
			dsvStart = retDSV
		}
		h.DSVCPU = dsvStart
		h.DSVStride = comCall(h.Device, 15, 3 /* DSV */)
		h.NextDSVSlot = 1
		h.DSVCache = make(map[uint64]*hostDSVEntry)
		h.DepthByVA = make(map[uint64]*hostDSVEntry)
		defHeap := d3d12HeapProperties{Type: 1 /* DEFAULT */, CreationNodeMask: 1, VisibleNodeMask: 1}
		depthDesc := d3d12ResourceDesc{
			Dimension:        3, // TEXTURE2D
			Width:            uint64(h.Width),
			Height:           h.Height,
			DepthOrArraySize: 1,
			MipLevels:        1,
			Format:           39, // DXGI_FORMAT_R32_TYPELESS (DSV=D32_FLOAT + SRV=R32_FLOAT pour Deferred Lighting!)
			SampleCount:      1,
			Layout:           0,   // UNKNOWN
			Flags:            0x2, // D3D12_RESOURCE_FLAG_ALLOW_DEPTH_STENCIL
		}
		type d3d12ClearValueDS struct {
			Format  uint32
			Depth   float32
			Stencil uint8
			_pad    [11]byte
		}
		type d3d12DSVDesc struct {
			Format        uint32
			ViewDimension uint32 // 3 = D3D12_DSV_DIMENSION_TEXTURE2D
			Flags         uint32
			MipSlice      uint32
		}
		optClr := d3d12ClearValueDS{Format: 40, Depth: 0.0, Stencil: 0}
		if int32(comCall(h.Device, 27, uintptr(unsafe.Pointer(&defHeap)), 0, uintptr(unsafe.Pointer(&depthDesc)), 0x10 /* DEPTH_WRITE */, uintptr(unsafe.Pointer(&optClr)), uintptr(unsafe.Pointer(&guidID3D12Resource[0])), uintptr(unsafe.Pointer(&h.DepthTex)))) >= 0 && h.DepthTex != 0 {
			dsvDesc := d3d12DSVDesc{Format: 40 /* D32_FLOAT */, ViewDimension: 3 /* TEXTURE2D */}
			// ID3D12Device::CreateDepthStencilView (slot 21)
			_ = comCall(h.Device, 21, h.DepthTex, uintptr(unsafe.Pointer(&dsvDesc)), h.DSVCPU)
			h.DefaultDSV = &hostDSVEntry{res: h.DepthTex, dsvCPU: h.DSVCPU, w: h.Width, h: h.Height, state: 0x10}
			slog.Info("Host D3D12 DepthStencilView R32_TYPELESS (D32_FLOAT+R32_FLOAT SRV) initialisé", "w", h.Width, "h", h.Height)
		}
	}

	// 2. CommandAllocator + CommandList (fermée au repos) + QueryInterface ID3D12Device2 / CommandList6 (Mesh Shaders)
	var dev2 uintptr
	if int32(comCall(h.Device, 0, uintptr(unsafe.Pointer(&guidID3D12Device2[0])), uintptr(unsafe.Pointer(&dev2)))) >= 0 && dev2 != 0 {
		h.Device2 = dev2
	}
	if int32(comCall(h.Device, 9, 0 /* DIRECT */, uintptr(unsafe.Pointer(&guidID3D12CommandAllocator[0])), uintptr(unsafe.Pointer(&h.CmdAlloc)))) < 0 || h.CmdAlloc == 0 {
		return
	}
	if int32(comCall(h.Device, 12, 0, 0 /* DIRECT */, h.CmdAlloc, 0, uintptr(unsafe.Pointer(&guidID3D12GraphicsCommandList[0])), uintptr(unsafe.Pointer(&h.CmdList)))) < 0 || h.CmdList == 0 {
		return
	}
	var cl6 uintptr
	if int32(comCall(h.CmdList, 0, uintptr(unsafe.Pointer(&guidID3D12GraphicsCommandList6[0])), uintptr(unsafe.Pointer(&cl6)))) >= 0 && cl6 != 0 {
		h.CmdList6 = cl6
		slog.Info("Host D3D12 Mesh Shaders SM 6.6 prêts (ID3D12Device2 + ID3D12GraphicsCommandList6)")
	}
	_ = comCall(h.CmdList, 9) // Close

	// 3. Fence + Event CPU/GPU
	if int32(comCall(h.Device, 36, 0, 0, uintptr(unsafe.Pointer(&guidID3D12Fence[0])), uintptr(unsafe.Pointer(&h.Fence)))) < 0 || h.Fence == 0 {
		return
	}
	h.FenceEvent, _, _ = procCreateEventW.Call(0, 0, 0, 0)

	// 4. Buffer d'upload persistant pour copier un framebuffer RGBA8 vers la SwapChain
	pitch := ((h.Width * 4) + 255) &^ 255
	uploadSize := uint64(pitch) * uint64(h.Height)
	heapProps := d3d12HeapProperties{Type: 2 /* UPLOAD */, CreationNodeMask: 1, VisibleNodeMask: 1}
	bufDesc := d3d12ResourceDesc{
		Dimension:        1, // BUFFER
		Width:            uploadSize,
		Height:           1,
		DepthOrArraySize: 1,
		MipLevels:        1,
		SampleCount:      1,
		Layout:           1, // ROW_MAJOR
	}
	var upBuf uintptr
	if int32(comCall(h.Device, 27,
		uintptr(unsafe.Pointer(&heapProps)), 0,
		uintptr(unsafe.Pointer(&bufDesc)),
		0x00000A83, // D3D12_RESOURCE_STATE_GENERIC_READ
		0,
		uintptr(unsafe.Pointer(&guidID3D12Resource[0])),
		uintptr(unsafe.Pointer(&upBuf)),
	)) >= 0 && upBuf != 0 {
		var mapped uintptr
		// ID3D12Resource::Map (slot 8)
		if int32(comCall(upBuf, 8, 0, 0, uintptr(unsafe.Pointer(&mapped)))) >= 0 && mapped != 0 {
			h.UploadBuf = upBuf
			h.UploadPtr = mapped
			h.UploadPitch = pitch
		}
	}

	// 5. Buffer READBACK optionnel pour capture d'écran (ASTRAL_SCREENSHOT=1 ou ASTRAL_3D_SCREENSHOT=1)
	// Alloué pour 8 octets/pixel (R16G16B16A16_FLOAT) afin de couvrir aussi bien le SwapChain RGBA8 que les RTs HDR FP16.
	if os.Getenv("ASTRAL_SCREENSHOT") == "1" || os.Getenv("ASTRAL_3D_SCREENSHOT") == "1" {
		rbHeap := d3d12HeapProperties{Type: 3 /* READBACK */, CreationNodeMask: 1, VisibleNodeMask: 1}
		rbPitch16 := (h.Width*8 + 255) &^ 255
		rbSize := uint64(rbPitch16) * uint64(h.Height)
		if os.Getenv("ASTRAL_3D_SCREENSHOT") == "1" && rbSize < (64<<20) {
			rbSize = 64 << 20 // Couvre les RTs offscreen 2560x1440 / 3840x2160 FP16
		}
		rbDesc := bufDesc
		rbDesc.Width = rbSize
		var rbBuf uintptr
		if int32(comCall(h.Device, 27,
			uintptr(unsafe.Pointer(&rbHeap)), 0,
			uintptr(unsafe.Pointer(&rbDesc)),
			0x400, // D3D12_RESOURCE_STATE_COPY_DEST
			0,
			uintptr(unsafe.Pointer(&guidID3D12Resource[0])),
			uintptr(unsafe.Pointer(&rbBuf)),
		)) >= 0 && rbBuf != 0 {
			var rbMapped uintptr
			if int32(comCall(rbBuf, 8, 0, 0, uintptr(unsafe.Pointer(&rbMapped)))) >= 0 && rbMapped != 0 {
				h.ReadbackBuf = rbBuf
				h.ReadbackPtr = rbMapped
				h.ReadbackPitch = pitch
			}
		}
	}

	h.initReplayPipeline()
	h.Ready = true
	// Affiche immédiatement le splash GTA VI Astral et l'anime en douceur jusqu'à l'arrivée du jeu
	if h.UploadBuf != 0 && h.UploadPtr != 0 {
		go func() {
			h.Present(0)
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()
			for range ticker.C {
				if IsIntroReached() {
					return
				}
				h.Present(0)
			}
		}()
	}
}

// DeviceRemovedReason interroge ID3D12Device::GetDeviceRemovedReason (slot 37) pour le diagnostic GPU.
func (h *HostD3D12) DeviceRemovedReason() uint32 {
	if h == nil || h.Device == 0 {
		return 0
	}
	return uint32(comCall(h.Device, 37))
}

func (h *HostD3D12) waitGPU() {
	if h.Queue == 0 || h.Fence == 0 {
		return
	}
	h.FenceValue++
	val := h.FenceValue
	hr := comCall(h.Queue, 14, h.Fence, uintptr(val)) // Signal
	if int32(hr) < 0 {
		slog.Error("Host D3D12 Queue::Signal échoué", "hr", fmt.Sprintf("0x%08X", uint32(hr)), "removedReason", fmt.Sprintf("0x%08X", h.DeviceRemovedReason()))
		return
	}
	if uint64(comCall(h.Fence, 8)) < val { // GetCompletedValue
		_ = comCall(h.Fence, 9, uintptr(val), h.FenceEvent) // SetEventOnCompletion
		_, _, _ = procWaitForSingleObj.Call(h.FenceEvent, 2000)
	}
}

// PresentClear présente la trame courante en effaçant le backbuffer avec clearColor (RGBA),
// en rejouant les Compute Dispatches + DrawInstanced hôtes (avec support des RenderTargets offscreen -> SRV),
// puis en appelant Present.
func (h *HostD3D12) PresentClear(syncInterval uint32, clearColor [4]float32, presentVA uint64, srcRGBA []byte, srcW, srcH, srcPitch uint32, dispatches []HostDispatchPass, draws ...HostDrawPass) {
	if h == nil || h.SwapChain == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	tStart := time.Now()
	var gapMs int64
	if !h.lastPresentAt.IsZero() {
		gapMs = tStart.Sub(h.lastPresentAt).Milliseconds()
	}
	h.lastPresentAt = tStart
	defer func() {
		dt := time.Since(tStart)
		if dt > 500*time.Millisecond {
			slog.Warn("HostD3D12 PresentClear lent", "ms", dt.Milliseconds(), "draws", len(draws), "dispatches", len(dispatches), "removedReason", fmt.Sprintf("0x%08X", h.DeviceRemovedReason()))
		} else if h.yuvFrameCount > 0 && h.yuvFrameCount < 600 && gapMs >= 100 {
			slog.Warn("HostD3D12 YUV écart trame élevé", "yuvFrame", h.yuvFrameCount, "gapMs", gapMs, "renderMs", dt.Milliseconds(), "draws", len(draws))
		}
	}()

	if h.Ready {
		// Enregistre systématiquement chaque backbuffer swapchain dès la trame 1 (y compris pendant le splash)
		if presentVA != 0 {
			if h.PresentVAs == nil {
				h.PresentVAs = make(map[uint64]bool)
			}
			h.PresentVAs[presentVA] = true
		}
		// Après l'apparition de l'UI (introReached), ne jamais écraser l'écran par un Present vide tout noir
		if h.introReached && len(draws) == 0 && len(srcRGBA) == 0 {
			return
		}
		idx := comCall(h.SwapChain3, 36) & 1 // GetCurrentBackBufferIndex
		bb := h.BackBuffers[idx]
		rtv := h.RTVStart + idx*h.RTVStride

		_ = comCall(h.CmdAlloc, 8)                // Allocator::Reset
		_ = comCall(h.CmdList, 10, h.CmdAlloc, 0) // CommandList::Reset

		// Pendant le chargement initial (avant l'arrivée de l'interface Scaleform à 8+ vrais draws/trame),
		// affiche le logo GTA VI Astral + barre de progression néon animée sur le backbuffer.
		realDraws := 0
		standinDoneThisFrame := false
		var gbufMRT0VA, gbufMRT1VA, gbufMRT2VA uint64
		for _, d := range draws {
			if !d.IsClear && d.VertexCount > 0 {
				realDraws++
			}
		}
		if realDraws >= 8 {
			h.introReached = true
			markIntroReached()
			ReportBootProgress(1.0)
			// Quitte l'écran de chargement du monde dès que la vraie scène 3D dessine (>= 25 draws,
			// ou >= 18 draws après 30 000 requêtes story000) pour ne pas rester bloqué sur l'overlay.
			if worldLoadingActive.Load() && worldLoadingEntered.Load() &&
				(realDraws >= 25 || (realDraws >= 18 && bootDSReads.Load() >= worldLoadBaseReads.Load()+30000)) {
				worldLoadingActive.Store(false)
			}
		} else if len(dispatches) > 0 {
			ReportBootProgress(0.92)
		}
		if !h.introReached && len(srcRGBA) == 0 && h.UploadBuf != 0 && h.UploadPtr != 0 {
			if splash := h.renderSplashRGBA(); len(splash) > 0 {
				srcRGBA = splash
				srcW = h.Width
				srcH = h.Height
				srcPitch = h.Width * 4
			}
		} else if h.introReached && worldLoadingActive.Load() && realDraws < 8 && len(srcRGBA) == 0 && h.UploadBuf != 0 && h.UploadPtr != 0 {
			// N'afficher l'écran de chargement Astral que sur les trames réellement vides (< 8 draws) :
			// dès que le jeu dessine ses artworks de chargement (11-13 draws) ou la scène 3D, le laisser s'afficher !
			worldLoadingEntered.Store(true)
			if wl := h.renderWorldLoadingRGBA(); len(wl) > 0 {
				srcRGBA = wl
				srcW = h.Width
				srcH = h.Height
				srcPitch = h.Width * 4
			}
		}

		if len(srcRGBA) > 0 && h.UploadBuf != 0 && h.UploadPtr != 0 && srcW > 0 && srcH > 0 {
			copyW := srcW
			if copyW > h.Width {
				copyW = h.Width
			}
			copyH := srcH
			if copyH > h.Height {
				copyH = h.Height
			}
			rowBytes := copyW * 4
			if srcPitch < rowBytes {
				srcPitch = rowBytes
			}
			dstSlice := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadPtr))), uintptr(h.UploadPitch)*uintptr(h.Height))
			for y := uint32(0); y < copyH; y++ {
				sOff := uintptr(y) * uintptr(srcPitch)
				dOff := uintptr(y) * uintptr(h.UploadPitch)
				if sOff+uintptr(rowBytes) <= uintptr(len(srcRGBA)) && dOff+uintptr(rowBytes) <= uintptr(len(dstSlice)) {
					copy(dstSlice[dOff:dOff+uintptr(rowBytes)], srcRGBA[sOff:sOff+uintptr(rowBytes)])
				}
			}

			b1 := d3d12ResourceBarrier{Resource: bb, Subresource: 0xFFFFFFFF, StateBefore: 0 /* PRESENT */, StateAfter: 0x400 /* COPY_DEST */}
			_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&b1)))

			dstLoc := d3d12TextureCopyLocation{Resource: bb, Type: 0 /* SUBRESOURCE_INDEX */}
			srcLoc := d3d12TextureCopyLocation{
				Resource: h.UploadBuf,
				Type:     1, // PLACED_FOOTPRINT
				Format:   28,
				Width:    h.Width,
				Height:   h.Height,
				Depth:    1,
				RowPitch: h.UploadPitch,
			}
			_ = comCall(h.CmdList, 16, uintptr(unsafe.Pointer(&dstLoc)), 0, 0, 0, uintptr(unsafe.Pointer(&srcLoc)), 0)

			b2 := d3d12ResourceBarrier{Resource: bb, Subresource: 0xFFFFFFFF, StateBefore: 0x400 /* COPY_DEST */, StateAfter: 0 /* PRESENT */}
			_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&b2)))
		} else {
			b1 := d3d12ResourceBarrier{Resource: bb, Subresource: 0xFFFFFFFF, StateBefore: 0 /* PRESENT */, StateAfter: 0x4 /* RENDER_TARGET */}
			_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&b1)))

			// ID3D12GraphicsCommandList::ClearRenderTargetView (slot 48)
			// Une fois les RT offscreen actifs, ne jamais effacer le backbuffer avec la couleur d'un RT offscreen
			// (ex: un masque/shadow RT effacé à blanc 1,1,1,1) : partir sur noir propre (0,0,0,1).
			bbClr := clearColor
			if len(h.PresentVAs) > 0 {
				bbClr = [4]float32{0, 0, 0, 1}
			}
			_ = comCall(h.CmdList, 48, rtv, uintptr(unsafe.Pointer(&bbClr[0])), 0, 0)

			// Cible de rendu intermédiaire HDR (R16G16B16A16_FLOAT) pour les passes destinées au backbuffer,
			// puis blit final vers la SwapChain R8G8B8A8_UNORM via BlitHDRToBBPSO.
			const finalRTVA = uint64(0xFFFFFFFFFFFF0001)
			drawRTV := rtv
			drawBBRes := bb
			var finalRT *hostRTEntry
			if h.BlitHDRToBBPSO != 0 && len(draws) > 0 {
				if frt := h.ensureHostRT(finalRTVA, h.Width, h.Height); frt != nil && frt.res != 0 {
					if frt.state != 0x4 {
						brF := d3d12ResourceBarrier{Resource: frt.res, Subresource: 0xFFFFFFFF, StateBefore: frt.state, StateAfter: 0x4 /* RENDER_TARGET */}
						_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brF)))
						frt.state = 0x4
					}
					_ = comCall(h.CmdList, 48, frt.rtvCPU, uintptr(unsafe.Pointer(&bbClr[0])), 0, 0)
					frt.initClear = true
					finalRT = frt
					drawRTV = frt.rtvCPU
					drawBBRes = frt.res
				}
			}

			// Mode UI/Vidéo fluide par défaut (ignore la 3D Mesh/Compute/DXIL lourde tant que ASTRAL_3D_WORLD != "1")
			uiOnly := os.Getenv("ASTRAL_3D_WORLD") != "1"
			// Rejeu matériel des Compute Shaders (Dispatch) sur le GPU Windows hôte (avec heaps SM 6.6 Bindless liés !)
			if !uiOnly && len(dispatches) > 0 && h.ComputeRootSig != 0 && h.ComputeUAVGPU != 0 {
				if h.SRVHeap != 0 {
					if h.SamplerHeap != 0 {
						heaps := [2]uintptr{h.SRVHeap, h.SamplerHeap}
						_ = comCall(h.CmdList, 28, 2, uintptr(unsafe.Pointer(&heaps[0]))) // SetDescriptorHeaps (SRV + Sampler SM 6.6)
					} else {
						heaps := [1]uintptr{h.SRVHeap}
						_ = comCall(h.CmdList, 28, 1, uintptr(unsafe.Pointer(&heaps[0])))
					}
				}
				_ = comCall(h.CmdList, 29, h.ComputeRootSig)            // SetComputeRootSignature
				_ = comCall(h.CmdList, 41, 1, uintptr(h.ComputeUAVGPU)) // SetComputeRootUnorderedAccessView(param=1, u0)
				if h.PageTableGPU != 0 {
					_ = comCall(h.CmdList, 39, 6, uintptr(h.PageTableGPU)) // SetComputeRootShaderResourceView(param=6, t0 space 2)
				}
				if h.NullSRVGPU != 0 {
					_ = comCall(h.CmdList, 31, 2, h.NullSRVGPU) // SetComputeRootDescriptorTable(t0)
					_ = comCall(h.CmdList, 31, 3, h.NullSRVGPU) // SetComputeRootDescriptorTable(t1)
					_ = comCall(h.CmdList, 31, 4, h.NullSRVGPU) // SetComputeRootDescriptorTable(t2)
					_ = comCall(h.CmdList, 31, 5, h.NullSRVGPU) // SetComputeRootDescriptorTable(t3)
				}
				for va, rt := range h.RTCache {
					if va == finalRTVA {
						continue
					}
					if rt != nil && rt.res != 0 && rt.state != 0x8 {
						br := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: rt.state, StateAfter: 0x8 /* UNORDERED_ACCESS */}
						_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
						rt.state = 0x8
					}
				}
				if h.PagePoolBuf != 0 && h.PagePoolState != 0x8 {
					brP := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: h.PagePoolState, StateAfter: 0x8 /* UNORDERED_ACCESS */}
					_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brP)))
					h.PagePoolState = 0x8
				}
				for idxCS, cs := range dispatches {
					if cs.HostPSO == 0 || cs.X == 0 || cs.Y == 0 || cs.Z == 0 {
						continue
					}
					if h.UploadCBPtr != 0 && h.UploadCBGPU != 0 {
						cbSlot := uint64((idxCS+480)%512) * 16384
						dstCB := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadCBPtr))), 192<<20)[cbSlot : cbSlot+16384]
						clear(dstCB)
						if len(cs.CBData) > 0 {
							cpN := len(cs.CBData)
							if cpN > 16128 {
								cpN = 16128
							}
							copy(dstCB[:cpN], cs.CBData[:cpN])
						}
						ud := unsafe.Slice((*uint32)(unsafe.Pointer(&dstCB[16128])), 64)
						copy(ud, cs.UserData[:])
						ud[63] = uint32(h.PrimaryBindlessHeapBase)
						_ = comCall(h.CmdList, 37, 0, uintptr(h.UploadCBGPU+cbSlot)) // SetComputeRootConstantBufferView(param=0, b0)
					}
					_ = comCall(h.CmdList, 25, cs.HostPSO) // SetPipelineState
					gx, gy, gz := cs.X, cs.Y, cs.Z
					if gx > 1024 {
						gx = 1024
					}
					if gy > 1024 {
						gy = 1024
					}
					if gz > 64 {
						gz = 64
					}
					_ = comCall(h.CmdList, 14, uintptr(gx), uintptr(gy), uintptr(gz)) // Dispatch
				}
				if h.PagePoolBuf != 0 && h.PagePoolState == 0x8 {
					uavP := d3d12ResourceBarrier{Type: 2 /* UAV */, Resource: h.PagePoolBuf}
					brP := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x8, StateAfter: 0xC0 /* ALL_SHADER_RESOURCE */}
					bars := [2]d3d12ResourceBarrier{uavP, brP}
					_ = comCall(h.CmdList, 26, 2, uintptr(unsafe.Pointer(&bars[0])))
					h.PagePoolState = 0xC0
				}
			}

			// Rejeu matériel des appels DrawInstanced sur le GPU Windows hôte
			h.texUploadOff = 0
			skipHostPresent := false
			yuvRenderedThisFrame := false
			if len(draws) > 0 && h.ReplayRootSig != 0 && h.ReplayPSO != 0 {
				if h.DefaultDSV != nil && h.DefaultDSV.dsvCPU != 0 {
					if h.DefaultDSV.state != 0x10 {
						brD := d3d12ResourceBarrier{Resource: h.DefaultDSV.res, Subresource: 0xFFFFFFFF, StateBefore: h.DefaultDSV.state, StateAfter: 0x10 /* DEPTH_WRITE */}
						_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brD)))
						h.DefaultDSV.state = 0x10
					}
					h.clearDSV(h.DefaultDSV.dsvCPU, 0.0) // Reverse-Z clear début de trame
				}
				for _, de := range h.DSVCache {
					if de != nil && de.res != 0 && de.dsvCPU != 0 {
						if de.state != 0x10 {
							brD := d3d12ResourceBarrier{Resource: de.res, Subresource: 0xFFFFFFFF, StateBefore: de.state, StateAfter: 0x10 /* DEPTH_WRITE */}
							_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brD)))
							de.state = 0x10
						}
						h.clearDSV(de.dsvCPU, 0.0)
					}
				}
				for _, de := range h.DSVCache {
					if de != nil && de.dsvCPU != 0 {
						if de.state != 0x10 {
							brD := d3d12ResourceBarrier{Resource: de.res, Subresource: 0xFFFFFFFF, StateBefore: de.state, StateAfter: 0x10 /* DEPTH_WRITE */}
							_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brD)))
							de.state = 0x10
						}
						h.clearDSV(de.dsvCPU, 0.0)
					}
				}
				vp := d3d12Viewport{Width: float32(h.Width), Height: float32(h.Height), MinDepth: 0, MaxDepth: 1}
				sc := d3d12Rect{Right: int32(h.Width), Bottom: int32(h.Height)}
				curVPW, curVPH := h.Width, h.Height
				_ = comCall(h.CmdList, 46, 1, uintptr(unsafe.Pointer(&drawRTV)), 0, 0) // OMSetRenderTargets
				_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vp)))            // RSSetViewports
				_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&sc)))            // RSSetScissorRects
				_ = comCall(h.CmdList, 20, 4)                                          // IASetPrimitiveTopology(TRIANGLELIST)
				if h.SRVHeap != 0 {
					if h.SamplerHeap != 0 {
						heaps := [2]uintptr{h.SRVHeap, h.SamplerHeap}
						_ = comCall(h.CmdList, 28, 2, uintptr(unsafe.Pointer(&heaps[0]))) // SetDescriptorHeaps (SRV + Sampler SM 6.6)
					} else {
						heaps := [1]uintptr{h.SRVHeap}
						_ = comCall(h.CmdList, 28, 1, uintptr(unsafe.Pointer(&heaps[0]))) // SetDescriptorHeaps
					}
				}
				_ = comCall(h.CmdList, 30, h.ReplayRootSig) // SetGraphicsRootSignature
				if h.PageTableGPU != 0 {
					_ = comCall(h.CmdList, 40, 6, uintptr(h.PageTableGPU)) // SetGraphicsRootShaderResourceView(param=6, t0 space 2)
				}
				if h.NullSRVGPU != 0 {
					_ = comCall(h.CmdList, 32, 1, h.NullSRVGPU) // t0
					_ = comCall(h.CmdList, 32, 3, h.NullSRVGPU) // t1
					_ = comCall(h.CmdList, 32, 4, h.NullSRVGPU) // t2
					_ = comCall(h.CmdList, 32, 5, h.NullSRVGPU) // t3
				}
				total := uint32(len(draws))
				if presentVA != 0 {
					if h.PresentVAs == nil {
						h.PresentVAs = make(map[uint64]bool)
					}
					h.PresentVAs[presentVA] = true
				}
				isBackbuffer := func(va uint64) bool {
					return va == 0 || va == presentVA || h.PresentVAs[va]
				}
				hasRealPSO := false
				hasPresentTarget := false
				for _, d := range draws {
					if d.IsClear {
						continue
					}
					if d.HostPSO != 0 {
						hasRealPSO = true
					}
					if d.TargetVA != 0 && isBackbuffer(d.TargetVA) {
						hasPresentTarget = true
					}
				}
				// Si l'UI est déjà active et qu'aucun draw de cette trame ne cible le backbuffer,
				// ne pas effacer ni présenter un backbuffer noir : mettre à jour uniquement les RT offscreen.
				skipHostPresent = h.introReached && len(h.PresentVAs) > 0 && !hasPresentTarget
				if len(draws) > 0 && (draws[0].FrameNumber%120 == 0 || (h.introReached && !h.introLogged)) {
					slog.Info("HostD3D12 PresentClear",
						"frame", draws[0].FrameNumber,
						"draws", len(draws),
						"presentVA", fmt.Sprintf("0x%X", presentVA),
						"hasRealPSO", hasRealPSO,
						"hasPresentTarget", hasPresentTarget,
						"skipHostPresent", skipHostPresent,
					)
					if h.introReached && !h.introLogged {
						h.introLogged = true
						for i, d := range draws {
							if i >= 24 {
								break
							}
							slog.Info("HostD3D12 IntroDraw",
								"i", i,
								"pso", fmt.Sprintf("0x%X", d.HostPSO),
								"tgt", fmt.Sprintf("0x%X", d.TargetVA),
								"srv", fmt.Sprintf("0x%X", d.SRVGuestVA),
								"cnt", d.VertexCount,
								"vb", len(d.VBData),
								"cb", len(d.CBData),
								"pscb", len(d.PSCBData),
								"hasTex", d.SRVTex != nil,
							)
						}
					}
				}
				// N'active les RenderTargets offscreen que si des backbuffers swapchain sont connus
				useOffscreenRT := len(h.PresentVAs) > 0 && (hasPresentTarget || skipHostPresent)
				curRTV := drawRTV
				curRTVCount := uint32(1)
				curTargetVA := uint64(0)
				vbOff := uint64(0)
				ibOff := uint64(0)
				bbDrawnThisFrame := false
				rtHasDraws := make(map[uint64]bool, 32)
				type gbufCand struct {
					m0, m1, m2 uint64
					cnt        int
				}
				gbufCounts := make(map[uint64]*gbufCand, 4)
				for _, dd := range draws {
					if dd.IsMesh && dd.NumTargets >= 2 && (dd.TargetW == 0 || dd.TargetW >= 1280) && dd.TargetVA != 0 && dd.ExtraTargetVAs[0] != 0 {
						c := gbufCounts[dd.TargetVA]
						if c == nil {
							c = &gbufCand{m0: dd.TargetVA, m1: dd.ExtraTargetVAs[0], m2: dd.ExtraTargetVAs[1]}
							gbufCounts[dd.TargetVA] = c
						}
						c.cnt++
					}
				}
				bestCnt := 0
				for _, c := range gbufCounts {
					if c.cnt > bestCnt {
						bestCnt = c.cnt
						gbufMRT0VA, gbufMRT1VA, gbufMRT2VA = c.m0, c.m1, c.m2
					}
				}
				csRootBound := false
				csDispatchCount := 0
				var lastCSPSO uintptr
				var meshBatchOffsets map[int]uint64
				cbAllocSlot := uint64(0)
				const maxCBSlots = uint64(12288) // 192 MiB / 16 KiB -> 0 collision sur 10000+ draws/dispatches !
				for idxPass, d := range draws {
					if uiOnly && (d.IsCompute || d.IsMesh || d.IsDepthOnly || d.IsDXIL) {
						continue
					}
					if d.IsCompute {
						meshBatchOffsets = nil
						if d.HostPSO != 0 && h.ComputeRootSig != 0 && ((d.MeshX > 0 && d.MeshY > 0 && d.MeshZ > 0) || d.IndirectArgVA != 0) {
							if !csRootBound {
								_ = comCall(h.CmdList, 29, h.ComputeRootSig) // SetComputeRootSignature
								_ = comCall(h.CmdList, 41, 1, uintptr(h.ComputeUAVGPU))
								if h.PageTableGPU != 0 {
									_ = comCall(h.CmdList, 39, 6, uintptr(h.PageTableGPU))
								}
								if h.NullSRVGPU != 0 {
									_ = comCall(h.CmdList, 31, 2, h.NullSRVGPU)
									_ = comCall(h.CmdList, 31, 3, h.NullSRVGPU)
									_ = comCall(h.CmdList, 31, 4, h.NullSRVGPU)
									_ = comCall(h.CmdList, 31, 5, h.NullSRVGPU)
								}
								for va, rt := range h.RTCache {
									if va == finalRTVA {
										continue
									}
									if rt != nil && rt.res != 0 {
										wantState := uint32(0xC0) // NON_PIXEL_SHADER_RESOURCE | PIXEL_SHADER_RESOURCE (G-Buffers lus en SRV par Compute !)
										if rt.isUAV {
											wantState = 0x8 // UNORDERED_ACCESS (cibles RWTexture2D écrites par Compute)
										}
										if rt.state != wantState {
											br := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: rt.state, StateAfter: wantState}
											_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
											rt.state = wantState
										}
									}
								}
								if h.PagePoolBuf != 0 && h.PagePoolState != 0x8 {
									brP := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: h.PagePoolState, StateAfter: 0x8 /* UNORDERED_ACCESS */}
									_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brP)))
									h.PagePoolState = 0x8
								}
								for _, de := range h.DepthByVA {
									if de != nil && de.res != 0 && de.state == 0x10 {
										brD := d3d12ResourceBarrier{Resource: de.res, Subresource: 0xFFFFFFFF, StateBefore: 0x10 /* DEPTH_WRITE */, StateAfter: 0xE0 /* DEPTH_READ|ALL_SHADER_RESOURCE */}
										_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brD)))
										de.state = 0xE0
									}
								}
								csRootBound = true
							}
							var curCSCBGPU uint64
							if h.UploadCBPtr != 0 && h.UploadCBGPU != 0 {
								cbSlot := (cbAllocSlot % maxCBSlots) * 16384
								cbAllocSlot++
								dstCB := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadCBPtr))), 192<<20)[cbSlot : cbSlot+16384]
								clear(dstCB)
								if len(d.CBData) > 0 {
									cpN := len(d.CBData)
									if cpN > 16128 {
										cpN = 16128
									}
									copy(dstCB[:cpN], d.CBData[:cpN])
								}
								ud := unsafe.Slice((*uint32)(unsafe.Pointer(&dstCB[16128])), 64)
								copy(ud, d.UserData[:])
								ud[63] = uint32(h.PrimaryBindlessHeapBase)
								curCSCBGPU = h.UploadCBGPU + cbSlot
								_ = comCall(h.CmdList, 37, 0, uintptr(curCSCBGPU))
							}
							if h.PagePoolBuf != 0 && lastCSPSO != 0 && d.HostPSO != lastCSPSO {
								uavBr := d3d12ResourceBarrier{Type: 2, Resource: h.PagePoolBuf}
								_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&uavBr)))
							}
							lastCSPSO = d.HostPSO
							if d.IndirectArgVA != 0 && h.CmdSigDispatch != 0 && h.prepareIndirectArgsFromPagePool(d.IndirectArgVA) {
								// prepareIndirectArgsFromPagePool a changé la ComputeRootSignature (ClampCS) :
								// en D3D12, SetComputeRootSignature invalide TOUS les paramètres racines Compute —
								// il FAUT ré-attacher b0 (UserData + CBData), u0, t0..t3 et PageTableGPU !
								_ = comCall(h.CmdList, 29, h.ComputeRootSig)
								if curCSCBGPU != 0 {
									_ = comCall(h.CmdList, 37, 0, uintptr(curCSCBGPU))
								}
								_ = comCall(h.CmdList, 41, 1, uintptr(h.ComputeUAVGPU))
								if h.NullSRVGPU != 0 {
									_ = comCall(h.CmdList, 31, 2, h.NullSRVGPU)
									_ = comCall(h.CmdList, 31, 3, h.NullSRVGPU)
									_ = comCall(h.CmdList, 31, 4, h.NullSRVGPU)
									_ = comCall(h.CmdList, 31, 5, h.NullSRVGPU)
								}
								if h.PageTableGPU != 0 {
									_ = comCall(h.CmdList, 39, 6, uintptr(h.PageTableGPU))
								}
								_ = comCall(h.CmdList, 25, d.HostPSO)
								_ = comCall(h.CmdList, 59, h.CmdSigDispatch, 1, h.IndirectScratchBuf, 0, 0, 0) // ExecuteIndirect(DISPATCH)
							} else if d.MeshX > 0 && d.MeshY > 0 && d.MeshZ > 0 {
								_ = comCall(h.CmdList, 25, d.HostPSO)
								gx, gy, gz := d.MeshX, d.MeshY, d.MeshZ
								if gx > 1024 {
									gx = 1024
								}
								if gy > 1024 {
									gy = 1024
								}
								if gz > 64 {
									gz = 64
								}
								_ = comCall(h.CmdList, 14, uintptr(gx), uintptr(gy), uintptr(gz))
							}
							csDispatchCount++
						}
						continue
					}
					if csRootBound {
						for va, rt := range h.RTCache {
							if va == finalRTVA {
								continue
							}
							if rt != nil && rt.res != 0 && rt.state == 0x8 {
								br := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: 0x8, StateAfter: 0xC0 /* ALL_SHADER_RESOURCE */}
								_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
								rt.state = 0xC0
							}
						}
						_ = comCall(h.CmdList, 30, h.ReplayRootSig)
						if h.PageTableGPU != 0 {
							_ = comCall(h.CmdList, 40, 6, uintptr(h.PageTableGPU))
						}
						if h.NullSRVGPU != 0 {
							_ = comCall(h.CmdList, 32, 1, h.NullSRVGPU)
							_ = comCall(h.CmdList, 32, 3, h.NullSRVGPU)
							_ = comCall(h.CmdList, 32, 4, h.NullSRVGPU)
							_ = comCall(h.CmdList, 32, 5, h.NullSRVGPU)
						}
						if h.PagePoolBuf != 0 && h.PagePoolState == 0x8 {
							uavP := d3d12ResourceBarrier{Type: 2 /* UAV */, Resource: h.PagePoolBuf}
							brP := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x8, StateAfter: 0xC0 /* ALL_SHADER_RESOURCE */}
							bars := [2]d3d12ResourceBarrier{uavP, brP}
							_ = comCall(h.CmdList, 26, 2, uintptr(unsafe.Pointer(&bars[0])))
							h.PagePoolState = 0xC0
						}
						for _, de := range h.DepthByVA {
							if de != nil && de.res != 0 && de.state == 0xE0 {
								brD := d3d12ResourceBarrier{Resource: de.res, Subresource: 0xFFFFFFFF, StateBefore: 0xE0, StateAfter: 0x10 /* DEPTH_WRITE */}
								_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brD)))
								de.state = 0x10
							}
						}
						csRootBound = false
						meshBatchOffsets = h.prepareMeshIndirectBatch(draws, idxPass)
					}
					if d.IsDepthClear {
						if de := h.ensureHostDSVEntry(d.TargetW, d.TargetH); de != nil && de.dsvCPU != 0 {
							if d.DSVGuestVA != 0 && h.DepthByVA != nil {
								h.DepthByVA[d.DSVGuestVA] = de
							}
							h.clearDSV(de.dsvCPU, d.ClearDepth)
						}
						continue
					}
					if d.IsClear {
						if useOffscreenRT && d.TargetVA != 0 && !isBackbuffer(d.TargetVA) {
							rtHasDraws[d.TargetVA] = false
							if rt := h.ensureHostRT(d.TargetVA, d.TargetW, d.TargetH); rt != nil {
								if rt.state != 0x4 {
									if h.NullSRVGPU != 0 {
										_ = comCall(h.CmdList, 32, 1, h.NullSRVGPU)
									}
									br := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: rt.state, StateAfter: 0x4 /* RENDER_TARGET */}
									_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
									rt.state = 0x4
								}
								clr := d.ClearColor
								_ = comCall(h.CmdList, 48, rt.rtvCPU, uintptr(unsafe.Pointer(&clr[0])), 0, 0)
								rt.initClear = true
								rt.hasContent = false
							}
						}
						continue
					}
					if !d.IsMesh && (d.VertexCount == 0 || d.InstanceCount == 0) {
						continue
					}
					if d.IsMesh && d.IndirectArgVA == 0 && (d.MeshX == 0 || d.MeshY == 0 || d.MeshZ == 0) {
						continue
					}
					// Ignorer les passes sans RTV ni DSV (sauf passes depth-only avec DSV actif)
					if useOffscreenRT && d.NumTargets == 0 && d.TargetVA == 0 && (!d.IsDepthOnly || h.DSVCPU == 0) {
						continue
					}
					pso := d.HostPSO
					if pso == 0 {
						// Laisser passer les composites plein écran (3 sommets) lisant un RT offscreen hôte
						// afin qu'ils atteignent le CopyResource vers le backbuffer même si leur PSO post-process est absent.
						isOffscreenBlit := !d.Indexed && d.VertexCount == 3 && d.SRVGuestVA != 0 && h.RTCache[d.SRVGuestVA] != nil
						if hasRealPSO && !isOffscreenBlit {
							continue
						}
						pso = h.ReplayPSO
					}
					// 1. Sélection des cibles RTV (backbuffer swapchain HDR ou 1..4 RenderTargets offscreen MRT)
					var wantRTVs [4]uintptr
					wantRTVs[0] = drawRTV
					wantRTVCount := uint32(1)
					wantTargetVA := uint64(0)
					wantW, wantH := h.Width, h.Height
					if useOffscreenRT && !isBackbuffer(d.TargetVA) {
						prepRT := func(va uint64, reqW, reqH uint32) *hostRTEntry {
							if va == 0 || isBackbuffer(va) {
								return nil
							}
							rt := h.ensureHostRT(va, reqW, reqH)
							if rt == nil {
								return nil
							}
							if rt.state != 0x4 {
								if h.NullSRVGPU != 0 {
									_ = comCall(h.CmdList, 32, 1, h.NullSRVGPU)
								}
								br := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: rt.state, StateAfter: 0x4 /* RENDER_TARGET */}
								_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
								rt.state = 0x4
							}
							if !rt.initClear {
								zeroClr := [4]float32{0, 0, 0, 0}
								_ = comCall(h.CmdList, 48, rt.rtvCPU, uintptr(unsafe.Pointer(&zeroClr[0])), 0, 0)
								rt.initClear = true
							}
							return rt
						}
						if r0 := prepRT(d.TargetVA, d.TargetW, d.TargetH); r0 != nil {
							wantRTVs[0] = r0.rtvCPU
							wantTargetVA = d.TargetVA
							wantW, wantH = r0.width, r0.height
							if d.NumTargets > 1 {
								for mi := uint32(1); mi < d.NumTargets && mi < 4; mi++ {
									if rExtra := prepRT(d.ExtraTargetVAs[mi-1], r0.width, r0.height); rExtra != nil && rExtra.width == r0.width && rExtra.height == r0.height {
										wantRTVs[wantRTVCount] = rExtra.rtvCPU
										wantRTVCount++
									}
								}
							}
						}
					}
					if d.IsDepthOnly && h.DSVCPU != 0 {
						dw, dh := d.TargetW, d.TargetH
						if dw == 0 || dh == 0 {
							dw, dh = h.Width, h.Height
						}
						de := h.ensureHostDSVEntry(dw, dh)
						var dsvH uintptr
						if de != nil {
							if de.res != 0 && de.state != 0x10 {
								brD := d3d12ResourceBarrier{Resource: de.res, Subresource: 0xFFFFFFFF, StateBefore: de.state, StateAfter: 0x10 /* DEPTH_WRITE */}
								_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brD)))
								de.state = 0x10
							}
							dsvH = de.dsvCPU
							if d.DSVGuestVA != 0 && h.DepthByVA != nil {
								h.DepthByVA[d.DSVGuestVA] = de
							}
						}
						if curRTVCount != 0 || curVPW != dw || curVPH != dh {
							_ = comCall(h.CmdList, 46, 0, 0, 0, uintptr(unsafe.Pointer(&dsvH))) // OMSetRenderTargets(0, nil, FALSE, &DSV)
							curRTV = 0
							curRTVCount = 0
							curTargetVA = 0
							vpDyn := d3d12Viewport{Width: float32(dw), Height: float32(dh), MinDepth: 0, MaxDepth: 1}
							scDyn := d3d12Rect{Right: int32(dw), Bottom: int32(dh)}
							_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vpDyn)))
							_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&scDyn)))
							curVPW, curVPH = dw, dh
						}
					} else if wantRTVs[0] != curRTV || wantRTVCount != curRTVCount || (d.IsMesh && curTargetVA == 0) {
						if curTargetVA != 0 && curTargetVA != wantTargetVA &&
							curTargetVA != d.ExtraTargetVAs[0] && curTargetVA != d.ExtraTargetVAs[1] && curTargetVA != d.ExtraTargetVAs[2] {
							if prevRT, ok := h.RTCache[curTargetVA]; ok && prevRT != nil && prevRT.res != 0 && prevRT.state == 0x4 {
								br := d3d12ResourceBarrier{Resource: prevRT.res, Subresource: 0xFFFFFFFF, StateBefore: 0x4, StateAfter: 0xC0 /* ALL_SHADER_RESOURCE */}
								_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
								prevRT.state = 0xC0
							}
						}
						var dsvArg uintptr
						var dsvH uintptr
						if (d.HasDSV || d.IsMesh) && h.DSVCPU != 0 && wantTargetVA != 0 {
							if de := h.ensureHostDSVEntry(wantW, wantH); de != nil && de.dsvCPU != 0 {
								if de.res != 0 && de.state != 0x10 {
									brD := d3d12ResourceBarrier{Resource: de.res, Subresource: 0xFFFFFFFF, StateBefore: de.state, StateAfter: 0x10 /* DEPTH_WRITE */}
									_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brD)))
									de.state = 0x10
								}
								dsvH = de.dsvCPU
								dsvArg = uintptr(unsafe.Pointer(&dsvH))
								if d.DSVGuestVA != 0 && h.DepthByVA != nil {
									h.DepthByVA[d.DSVGuestVA] = de
								}
							}
						}
						_ = comCall(h.CmdList, 46, uintptr(wantRTVCount), uintptr(unsafe.Pointer(&wantRTVs[0])), 0, dsvArg) // OMSetRenderTargets
						curRTV = wantRTVs[0]
						curRTVCount = wantRTVCount
						curTargetVA = wantTargetVA
						if curVPW != wantW || curVPH != wantH {
							vpDyn := d3d12Viewport{Width: float32(wantW), Height: float32(wantH), MinDepth: 0, MaxDepth: 1}
							scDyn := d3d12Rect{Right: int32(wantW), Bottom: int32(wantH)}
							_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vpDyn)))
							_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&scDyn)))
							curVPW, curVPH = wantW, wantH
						}
					}
					// 2. Liaison du SRV t0 : priorité au RenderTarget offscreen hôte si SRVGuestVA correspond !
					if d.SRVGuestVA != 0 && d.SRVGuestVA != curTargetVA {
						if srcRT, ok := h.RTCache[d.SRVGuestVA]; ok && srcRT != nil {
							// Stand-in Deferred Ambient + G-Buffer 3D Lighting sur le Tonemap final (détection dynamique ASLR-proof) :
							// éclaire la vraie géométrie 3D du G-Buffer MRT1 + MRT0 Albedo + MRT2 tout en préservant 100% du vrai HDR
							// du jeu et l'overlay UI alpha-blended par-dessus !
							if !uiOnly && curTargetVA == 0 && d.TargetVA == presentVA && !yuvRenderedThisFrame && !standinDoneThisFrame &&
								!d.Indexed && d.VertexCount == 3 && len(draws) >= 500 &&
								h.DeferredStandinPSO != 0 && gbufMRT1VA != 0 && rtHasDraws[gbufMRT0VA] {
								rtNorm := h.RTCache[gbufMRT1VA]
								if rtNorm != nil && rtNorm.res != 0 {
									prepSRV := func(rt *hostRTEntry) uintptr {
										if rt == nil || rt.res == 0 {
											return h.NullSRVGPU
										}
										if rt.state != 0xC0 {
											br := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: rt.state, StateAfter: 0xC0}
											_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
											rt.state = 0xC0
										}
										return rt.srvGPU
									}
									srvHDR := prepSRV(srcRT)
									srvAlb := prepSRV(h.RTCache[gbufMRT0VA])
									srvNorm := prepSRV(rtNorm)
									srvSky := prepSRV(h.RTCache[gbufMRT2VA])
									if curVPW != h.Width || curVPH != h.Height {
										vpB := d3d12Viewport{Width: float32(h.Width), Height: float32(h.Height), MinDepth: 0, MaxDepth: 1}
										scB := d3d12Rect{Right: int32(h.Width), Bottom: int32(h.Height)}
										_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vpB)))
										_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&scB)))
										curVPW, curVPH = h.Width, h.Height
									}
									_ = comCall(h.CmdList, 20, 4) // TRIANGLELIST
									_ = comCall(h.CmdList, 25, h.DeferredStandinPSO)
									_ = comCall(h.CmdList, 32, 1, srvHDR)
									_ = comCall(h.CmdList, 32, 3, srvAlb)
									_ = comCall(h.CmdList, 32, 4, srvNorm)
									_ = comCall(h.CmdList, 32, 5, srvSky)
									_ = comCall(h.CmdList, 12, 3, 1, 0, 0)
									standinDoneThisFrame = true
									bbDrawnThisFrame = true
									continue
								}
							}
							// Si ce draw est un composite plein écran (3 sommets) vers le backbuffer hôte OU un autre RT offscreen
							// (ex: vidéo 4K YUV 0xB58000000 -> 0x105B7A0000 -> backbuffer, ou passe post-process sans PSO compilé),
							// copier directement srcRT -> dstRes par CopyResource. En revanche, les vrais shaders 3D DXIL SM 6.6
							// compilés (d.IsDXIL && d.HostPSO != 0) s'exécutent réellement sur le GPU hôte avec srcRT lié en SRV t0 !
							isUIOverlayOnBB := curTargetVA == 0 && (bbDrawnThisFrame || yuvRenderedThisFrame) && !d.Indexed && d.VertexCount == 3 && h.BlitHDRToHDRBlendPSO != 0
							if !d.Indexed && d.VertexCount == 3 && (isUIOverlayOnBB || !(d.IsDXIL && d.HostPSO != 0)) && (h.GammaCompositePSO == 0 || d.HostPSO != h.GammaCompositePSO) {
								var dstRes uintptr
								var dstRT *hostRTEntry
								if curTargetVA == 0 {
									if yuvRenderedThisFrame {
										// Pendant la vidéo 4K YUV, superpose uniquement l'overlay UI Scaleform plein écran
										// (3840x2160 : logo GTA VI, crédits d'intro, sous-titres) en alpha-blend filtré.
										if d.SRVGuestVA == h.lastYUVTargetVA || !rtHasDraws[d.SRVGuestVA] || h.BlitHDRToHDRBlendPSO == 0 ||
											srcRT.width < 1920 || srcRT.height < 1080 {
											continue
										}
										bbDrawnThisFrame = true
									}
									if bbDrawnThisFrame {
										// Un rendu 3D a déjà été écrit dans le backbuffer sur cette trame :
										// - si srcRT vient d'être effacé (UI transparente vide, 0 draw), ignorer pour ne pas effacer la 3D !
										// - sinon, superposer en alpha-blend (BlitHDRToHDRBlendPSO) pour ne JAMAIS écraser la 3D en noir !
										if !rtHasDraws[d.SRVGuestVA] {
											continue
										}
									}
									dstRes = drawBBRes
								} else if drt, dok := h.RTCache[curTargetVA]; dok && drt != nil {
									dstRes = drt.res
									dstRT = drt
								}
								dstW, dstH := h.Width, h.Height
								if dstRT != nil {
									dstW, dstH = dstRT.width, dstRT.height
								}
								needAlphaBlend := dstRT == nil && bbDrawnThisFrame && h.BlitHDRToHDRBlendPSO != 0
								if !needAlphaBlend && dstRes != 0 && dstRes != srcRT.res && srcRT.width == dstW && srcRT.height == dstH {
									if srcRT.state != 0x800 {
										brSrc := d3d12ResourceBarrier{Resource: srcRT.res, Subresource: 0xFFFFFFFF, StateBefore: srcRT.state, StateAfter: 0x800 /* COPY_SOURCE */}
										_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brSrc)))
										srcRT.state = 0x800
									}
									brDst1 := d3d12ResourceBarrier{Resource: dstRes, Subresource: 0xFFFFFFFF, StateBefore: 0x4 /* RENDER_TARGET */, StateAfter: 0x400 /* COPY_DEST */}
									_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brDst1)))
									// ID3D12GraphicsCommandList::CopyResource (slot 17)
									_ = comCall(h.CmdList, 17, dstRes, srcRT.res)
									brDst2 := d3d12ResourceBarrier{Resource: dstRes, Subresource: 0xFFFFFFFF, StateBefore: 0x400 /* COPY_DEST */, StateAfter: 0x4 /* RENDER_TARGET */}
									_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brDst2)))
									if dstRT != nil {
										dstRT.state = 0x4
										if rtHasDraws[d.SRVGuestVA] || srcRT.hasContent {
											rtHasDraws[curTargetVA] = true
											dstRT.hasContent = true
										}
									} else {
										bbDrawnThisFrame = true
									}
									continue
								} else if dstRes != 0 && dstRes != srcRT.res && h.BlitHDRToHDRPSO != 0 {
									// Blit bilinéaire cross-résolution (ex: UI Scaleform 3840x2160 -> finalRT 1280x720)
									if srcRT.state != 0xC0 {
										brSrc := d3d12ResourceBarrier{Resource: srcRT.res, Subresource: 0xFFFFFFFF, StateBefore: srcRT.state, StateAfter: 0xC0 /* ALL_SHADER_RESOURCE */}
										_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brSrc)))
										srcRT.state = 0xC0
									}
									if curVPW != dstW || curVPH != dstH {
										vpB := d3d12Viewport{Width: float32(dstW), Height: float32(dstH), MinDepth: 0, MaxDepth: 1}
										scB := d3d12Rect{Right: int32(dstW), Bottom: int32(dstH)}
										_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vpB)))
										_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&scB)))
										curVPW, curVPH = dstW, dstH
									}
									_ = comCall(h.CmdList, 20, 4) // TRIANGLELIST
									blitPSO := h.BlitHDRToHDRPSO
									if dstRT == nil && bbDrawnThisFrame && h.BlitHDRToHDRBlendPSO != 0 {
										// Composite UI Scaleform (ex: 0x1053E30000) PAR-DESSUS la scène 3D/vidéo déjà dessinée
										// sur le SwapChain : alpha blend (ONE, INV_SRC_ALPHA) pour préserver 100% de la 3D !
										blitPSO = h.BlitHDRToHDRBlendPSO
									}
									_ = comCall(h.CmdList, 25, blitPSO)
									_ = comCall(h.CmdList, 32, 1, srcRT.srvGPU)
									_ = comCall(h.CmdList, 12, 3, 1, 0, 0)
									if dstRT != nil {
										if rtHasDraws[d.SRVGuestVA] || srcRT.hasContent {
											rtHasDraws[curTargetVA] = true
											dstRT.hasContent = true
										}
									} else {
										bbDrawnThisFrame = true
									}
									continue
								}
							}
							if srcRT.state != 0xC0 {
								br := d3d12ResourceBarrier{Resource: srcRT.res, Subresource: 0xFFFFFFFF, StateBefore: srcRT.state, StateAfter: 0xC0 /* NON_PIXEL | PIXEL_SHADER_RESOURCE */}
								_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
								srcRT.state = 0xC0
							}
							_ = comCall(h.CmdList, 32, 1, srcRT.srvGPU)
							goto srvBound
						}
					}
					if d.SRVTex != nil {
						srvGPU := h.ensureHostTexture(d.SRVTex)
						if srvGPU != 0 {
							_ = comCall(h.CmdList, 32, 1, srvGPU) // SetGraphicsRootDescriptorTable(param=1, t0)
						}
					} else if h.NullSRVGPU != 0 {
						_ = comCall(h.CmdList, 32, 1, h.NullSRVGPU)
					}
				srvBound:
					// Liaison des SRV supplémentaires t1..t3 (params 3..5) — priorité aux RenderTargets offscreen (ex: masque scroll Scaleform)
					for ei := 0; ei < 3; ei++ {
						paramIdx := uintptr(3 + ei)
						if va := d.ExtraSRVGuestVAs[ei]; va != 0 && va != curTargetVA {
							if srcRT, ok := h.RTCache[va]; ok && srcRT != nil {
								if srcRT.state != 0xC0 {
									br := d3d12ResourceBarrier{Resource: srcRT.res, Subresource: 0xFFFFFFFF, StateBefore: srcRT.state, StateAfter: 0xC0}
									_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br)))
									srcRT.state = 0xC0
								}
								_ = comCall(h.CmdList, 32, paramIdx, srcRT.srvGPU)
								continue
							}
						}
						if d.ExtraSRVs[ei] != nil {
							if eg := h.ensureHostTexture(d.ExtraSRVs[ei]); eg != 0 {
								_ = comCall(h.CmdList, 32, paramIdx, eg)
								continue
							}
						}
						if h.NullSRVGPU != 0 {
							_ = comCall(h.CmdList, 32, paramIdx, h.NullSRVGPU)
						}
					}
					if curTargetVA == 0 && yuvRenderedThisFrame && d.IsDXIL {
						// Ne pas écraser une trame vidéo Bink2 (ex. "ROCKSTAR GAMES PRESENTS") sur le backbuffer par une passe 3D DXIL.
						continue
					}
					if h.GammaCompositePSO != 0 && d.HostPSO == h.GammaCompositePSO && curTargetVA != 0 && yuvRenderedThisFrame && d.SRVGuestVA == h.lastYUVTargetVA {
						// La vidéo Bink2 4K est déjà dessinée en BT.709 sur le backbuffer : ne pas écraser l'overlay UI 4K (0x1053E30000)
						// par GammaCompositePSO (v=4, psSRVs=[1]) qui peindrait un dégradé UV vert/rouge par-dessus la vidéo !
						continue
					}
					if h.GammaCompositePSO != 0 && d.HostPSO == h.GammaCompositePSO && !d.Indexed && d.VertexCount == 3 {
						if curTargetVA == 0 && yuvRenderedThisFrame {
							continue
						}
						if h.UploadCBPtr != 0 && (len(d.PSCBData) > 0 || len(d.CBData) > 0) {
							cbAll := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadCBPtr))), 192<<20)
							psSlot := uint64((idxPass*2+1)%1024) * 16384
							dstPS := cbAll[psSlot : psSlot+16384]
							clear(dstPS)
							if len(d.PSCBData) > 0 {
								copy(dstPS, d.PSCBData)
							} else {
								copy(dstPS, d.CBData)
							}
							_ = comCall(h.CmdList, 38, 2, uintptr(h.UploadCBGPU+psSlot)) // b1 (PS)
						}
						_ = comCall(h.CmdList, 20, 4)                   // TRIANGLELIST
						_ = comCall(h.CmdList, 25, h.GammaCompositePSO) // SetPipelineState(GammaCompositePSO)
						_ = comCall(h.CmdList, 12, 3, 1, 0, 0)          // DrawInstanced(3, 1, 0, 0)
						continue
					}
					// Passe vidéo Bink2 4K YUV420p (Y=t0 3840x2160, U=t1 1920x1080, V=t2 1920x1080 en R8_UNORM) :
					// utiliser notre PSO BT.709 matériel dédié pour garantir un décodage couleur complet sans
					// dépendre des 3 opcodes manquants du shader invité 73/76.
					if h.YUVPSO != 0 && d.SRVTex != nil && d.ExtraSRVs[0] != nil && d.ExtraSRVs[1] != nil &&
						d.SRVTex.Format == 61 && d.SRVTex.Width >= 1920 &&
						d.ExtraSRVs[0].Width == d.SRVTex.Width/2 && d.ExtraSRVs[1].Width == d.SRVTex.Width/2 {
						h.yuvFrameCount++
						if h.yuvFrameCount == 1 || h.yuvFrameCount == 60 {
							var yMin, yMax byte = 255, 0
							var yNonZero int
							for k := 0; k < len(d.SRVTex.Pixels); k += 64 {
								v := d.SRVTex.Pixels[k]
								if v < yMin {
									yMin = v
								}
								if v > yMax {
									yMax = v
								}
								if v != 0 {
									yNonZero++
								}
							}
							slog.Info("HostD3D12 Bink2 4K YUV vidéo actif (PSO BT.709)",
								"yuvFrame", h.yuvFrameCount,
								"y", fmt.Sprintf("%dx%d", d.SRVTex.Width, d.SRVTex.Height),
								"yMin", yMin, "yMax", yMax, "yNonZeroSample", yNonZero,
								"tgt", fmt.Sprintf("0x%X", curTargetVA))
						}
						if egY := h.ensureHostTexture(d.SRVTex); egY != 0 {
							_ = comCall(h.CmdList, 32, 1, egY)
						}
						if egU := h.ensureHostTexture(d.ExtraSRVs[0]); egU != 0 {
							_ = comCall(h.CmdList, 32, 3, egU)
						}
						if egV := h.ensureHostTexture(d.ExtraSRVs[1]); egV != 0 {
							_ = comCall(h.CmdList, 32, 4, egV)
						}
						_ = comCall(h.CmdList, 20, 4)        // TRIANGLELIST
						_ = comCall(h.CmdList, 25, h.YUVPSO) // SetPipelineState(YUVPSO)
						_ = comCall(h.CmdList, 12, 3, 1, 0, 0)
						// Affiche aussi directement la vidéo 4K sur le backbuffer hôte (rtv) et garantit Present.
						yuvRenderedThisFrame = true
						h.framesSinceYUV = 0
						if curTargetVA != 0 {
							h.lastYUVTargetVA = curTargetVA
						}
						skipHostPresent = false
						if curTargetVA != 0 {
							_ = comCall(h.CmdList, 46, 1, uintptr(unsafe.Pointer(&drawRTV)), 0, 0)
							_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vp)))
							_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&sc)))
							_ = comCall(h.CmdList, 12, 3, 1, 0, 0)
							_ = comCall(h.CmdList, 46, 1, uintptr(unsafe.Pointer(&curRTV)), 0, 0)
							vpRestore := d3d12Viewport{Width: float32(curVPW), Height: float32(curVPH), MinDepth: 0, MaxDepth: 1}
							scRestore := d3d12Rect{Right: int32(curVPW), Bottom: int32(curVPH)}
							_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vpRestore)))
							_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&scRestore)))
						}
						continue
					}
					topo := d.Topology
					if topo == 0 || topo == 17 || topo >= 32 {
						// Topologie par défaut ou Xbox RECTLIST -> TRIANGLELIST (4) sur PC
						topo = 4
					}
					_ = comCall(h.CmdList, 20, uintptr(topo)) // IASetPrimitiveTopology
					_ = comCall(h.CmdList, 25, pso)           // SetPipelineState
					// Upload Constant Buffers VS (b0, param 0) et PS (b1, param 2) : 16 KiB alignés chacun
					if h.UploadCBPtr != 0 && h.UploadCBGPU != 0 {
						cbAll := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadCBPtr))), 192<<20)
						vsSlot := (cbAllocSlot % maxCBSlots) * 16384
						cbAllocSlot++
						dstVS := cbAll[vsSlot : vsSlot+16384]
						clear(dstVS)
						if len(d.CBData) > 0 {
							cpN := len(d.CBData)
							if cpN > 16128 {
								cpN = 16128
							}
							copy(dstVS[:cpN], d.CBData[:cpN])
						} else {
							*(*uint32)(unsafe.Pointer(&dstVS[0])) = d.FrameNumber
							*(*uint32)(unsafe.Pointer(&dstVS[4])) = d.PassIndex
							*(*uint32)(unsafe.Pointer(&dstVS[8])) = total
						}
						udVS := unsafe.Slice((*uint32)(unsafe.Pointer(&dstVS[16128])), 64)
						copy(udVS, d.UserData[:])
						udVS[63] = uint32(h.PrimaryBindlessHeapBase)
						_ = comCall(h.CmdList, 38, 0, uintptr(h.UploadCBGPU+vsSlot)) // b0 (VS/MS)

						if len(d.PSCBData) > 0 {
							psSlot := (cbAllocSlot % maxCBSlots) * 16384
							cbAllocSlot++
							dstPS := cbAll[psSlot : psSlot+16384]
							clear(dstPS)
							cpN := len(d.PSCBData)
							if cpN > 16128 {
								cpN = 16128
							}
							copy(dstPS[:cpN], d.PSCBData[:cpN])
							udPS := unsafe.Slice((*uint32)(unsafe.Pointer(&dstPS[16128])), 64)
							copy(udPS, d.UserData[:])
							udPS[63] = uint32(h.PrimaryBindlessHeapBase)
							_ = comCall(h.CmdList, 38, 2, uintptr(h.UploadCBGPU+psSlot)) // b1 (PS)
						} else {
							_ = comCall(h.CmdList, 38, 2, uintptr(h.UploadCBGPU+vsSlot)) // b1 (PS = b0, 0 copie !)
						}
					}
					if d.IsMesh {
						if h.CmdList6 != 0 && d.HostPSO != 0 {
							if offBatch, okBatch := meshBatchOffsets[idxPass]; okBatch && h.CmdSigDispatchMesh != 0 {
								// Exécution GPU-driven ExecuteIndirect(DISPATCH_MESH) batchée (0 barrière, 0 ClampCS par draw !)
								_ = comCall(h.CmdList, 59, h.CmdSigDispatchMesh, 1, h.IndirectScratchBuf, uintptr(offBatch), 0, 0)
								if curTargetVA != 0 {
									rtHasDraws[curTargetVA] = true
								} else if !d.IsDepthOnly {
									bbDrawnThisFrame = true
								}
							} else if d.IndirectArgVA != 0 && h.CmdSigDispatchMesh != 0 && h.prepareIndirectArgsFromPagePool(d.IndirectArgVA) {
								// Exécution GPU-driven ExecuteIndirect(DISPATCH_MESH) lisant le compte réel en VRAM DEFAULT !
								_ = comCall(h.CmdList, 25, pso) // Restaure le Mesh PSO après ClampCS
								_ = comCall(h.CmdList, 59, h.CmdSigDispatchMesh, 1, h.IndirectScratchBuf, 0, 0, 0)
								if curTargetVA != 0 {
									rtHasDraws[curTargetVA] = true
								} else if !d.IsDepthOnly {
									bbDrawnThisFrame = true
								}
							} else if d.MeshX > 0 && d.MeshY > 0 && d.MeshZ > 0 {
								// Exécution matérielle Mesh Shader SM 6.6 : ID3D12GraphicsCommandList6::DispatchMesh (slot 79)
								mx, my, mz := d.MeshX, d.MeshY, d.MeshZ
								if mx > 65535 {
									mx = 65535
								}
								if my > 65535 {
									my = 65535
								}
								if mz > 65535 {
									mz = 65535
								}
								_ = comCall(h.CmdList6, 79, uintptr(mx), uintptr(my), uintptr(mz))
								if curTargetVA != 0 {
									rtHasDraws[curTargetVA] = true
								} else if !d.IsDepthOnly {
									bbDrawnThisFrame = true
								}
							}
						}
						continue
					}
					// Expansion Xbox RECTLIST (topo=17, 3 sommets par rectangle -> 2 triangles = 6 sommets, tout stride >= 12)
					// Détecte automatiquement le sommet d'angle droit (V0, V1 ou V2) via produit scalaire pour supporter tous les ordres Xbox.
					drawVB := d.VBData
					drawCnt := d.VertexCount
					if !d.Indexed && (d.Topology == 17 || d.Topology >= 32) && d.VertexCount >= 3 && d.VertexCount%3 == 0 && d.VBStride >= 12 && d.VBStride%4 == 0 && uint32(len(d.VBData)) >= d.VertexCount*d.VBStride {
						st := d.VBStride
						numRects := d.VertexCount / 3
						expanded := make([]byte, numRects*6*st)
						v3 := make([]byte, st)
						absF := func(x float32) float32 {
							if x < 0 {
								return -x
							}
							return x
						}
						for r := uint32(0); r < numRects; r++ {
							v0 := d.VBData[(r*3+0)*st : (r*3+1)*st]
							v1 := d.VBData[(r*3+1)*st : (r*3+2)*st]
							v2 := d.VBData[(r*3+2)*st : (r*3+3)*st]
							f0 := unsafe.Slice((*float32)(unsafe.Pointer(&v0[0])), st/4)
							f1 := unsafe.Slice((*float32)(unsafe.Pointer(&v1[0])), st/4)
							f2 := unsafe.Slice((*float32)(unsafe.Pointer(&v2[0])), st/4)
							px, py := 0, 1
							if st == 12 {
								px, py = 1, 2
							}
							// Produit scalaire des 2 arêtes à chaque sommet : le plus proche de 0 est l'angle droit
							d0 := absF((f1[px]-f0[px])*(f2[px]-f0[px]) + (f1[py]-f0[py])*(f2[py]-f0[py]))
							d1 := absF((f0[px]-f1[px])*(f2[px]-f1[px]) + (f0[py]-f1[py])*(f2[py]-f1[py]))
							d2 := absF((f0[px]-f2[px])*(f1[px]-f2[px]) + (f0[py]-f2[py])*(f1[py]-f2[py]))
							// a, b = les 2 sommets de la diagonale, c = le sommet d'angle droit -> V3 = a + b - c
							va, vb, vc := v1, v2, v0
							fa, fb, fc := f1, f2, f0
							if d1 <= d0 && d1 <= d2 {
								va, vb, vc = v0, v2, v1
								fa, fb, fc = f0, f2, f1
							} else if d2 <= d0 && d2 <= d1 {
								va, vb, vc = v0, v1, v2
								fa, fb, fc = f0, f1, f2
							}
							copy(v3, vb)
							f3 := unsafe.Slice((*float32)(unsafe.Pointer(&v3[0])), st/4)
							if st == 12 {
								f3[1] = fa[1] + fb[1] - fc[1]
								f3[2] = fa[2] + fb[2] - fc[2]
							} else {
								f3[0] = fa[0] + fb[0] - fc[0]
								f3[1] = fa[1] + fb[1] - fc[1]
								f3[2] = fa[2] + fb[2] - fc[2]
								if st == 24 {
									f3[4] = fa[4] + fb[4] - fc[4]
									f3[5] = fa[5] + fb[5] - fc[5]
								} else if st == 20 {
									f3[3] = fa[3] + fb[3] - fc[3]
									f3[4] = fa[4] + fb[4] - fc[4]
								}
							}
							base := r * 6 * st
							copy(expanded[base+0*st:], vc)
							copy(expanded[base+1*st:], va)
							copy(expanded[base+2*st:], vb)
							copy(expanded[base+3*st:], va)
							copy(expanded[base+4*st:], v3)
							copy(expanded[base+5*st:], vb)
						}
						drawVB = expanded
						drawCnt = numRects * 6
					}
					// Upload Vertex Buffer si fourni par le titre
					if len(drawVB) > 0 && d.VBStride > 0 && h.UploadVBPtr != 0 && h.UploadVBGPU != 0 {
						nBytes := uint64(len(drawVB))
						if vbOff+nBytes <= (32 << 20) {
							dstVB := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadVBPtr))), 32<<20)[vbOff : vbOff+nBytes]
							copy(dstVB, drawVB)
							vbv := d3d12VertexBufferView{
								BufferLocation: h.UploadVBGPU + vbOff,
								SizeInBytes:    uint32(nBytes),
								StrideInBytes:  d.VBStride,
							}
							// ID3D12GraphicsCommandList::IASetVertexBuffers (slot 44)
							_ = comCall(h.CmdList, 44, 0, 1, uintptr(unsafe.Pointer(&vbv)))
							vbOff = (vbOff + nBytes + 255) &^ 255
						}
					}
					// Upload Vertex Buffers supplémentaires (slots 1..3 pour maillages 3D multi-flux)
					for evbIdx := 0; evbIdx < 3; evbIdx++ {
						evb := d.ExtraVBs[evbIdx]
						if len(evb.Data) > 0 && evb.Stride > 0 && h.UploadVBPtr != 0 && h.UploadVBGPU != 0 {
							nBytes := uint64(len(evb.Data))
							if vbOff+nBytes <= (32 << 20) {
								dstVB := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadVBPtr))), 32<<20)[vbOff : vbOff+nBytes]
								copy(dstVB, evb.Data)
								vbv := d3d12VertexBufferView{
									BufferLocation: h.UploadVBGPU + vbOff,
									SizeInBytes:    uint32(nBytes),
									StrideInBytes:  evb.Stride,
								}
								_ = comCall(h.CmdList, 44, uintptr(1+evbIdx), 1, uintptr(unsafe.Pointer(&vbv)))
								vbOff = (vbOff + nBytes + 255) &^ 255
							}
						}
					}
					if d.Indexed && len(d.IBData) > 0 && h.UploadIBPtr != 0 && h.UploadIBGPU != 0 {
						nBytes := uint64(len(d.IBData))
						if ibOff+nBytes <= (16 << 20) {
							dstIB := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.UploadIBPtr))), 16<<20)[ibOff : ibOff+nBytes]
							copy(dstIB, d.IBData)
							ibFmt := d.IBFormat
							if ibFmt != 57 && ibFmt != 42 {
								ibFmt = 57 // DXGI_FORMAT_R16_UINT
							}
							ibv := d3d12IndexBufferView{
								BufferLocation: h.UploadIBGPU + ibOff,
								SizeInBytes:    uint32(nBytes),
								Format:         ibFmt,
							}
							// ID3D12GraphicsCommandList::IASetIndexBuffer (slot 43)
							_ = comCall(h.CmdList, 43, uintptr(unsafe.Pointer(&ibv)))
							ibOff = (ibOff + nBytes + 255) &^ 255
							// ID3D12GraphicsCommandList::DrawIndexedInstanced (slot 13)
							_ = comCall(h.CmdList, 13, uintptr(d.VertexCount), uintptr(d.InstanceCount), uintptr(d.StartVertex), uintptr(d.BaseVertex), uintptr(d.StartInstance))
							if curTargetVA != 0 {
								rtHasDraws[curTargetVA] = true
								if crt := h.RTCache[curTargetVA]; crt != nil {
									crt.hasContent = true
								}
							} else {
								bbDrawnThisFrame = true
							}
							continue
						}
					}
					_ = comCall(h.CmdList, 12, uintptr(drawCnt), uintptr(d.InstanceCount), uintptr(d.StartVertex), uintptr(d.StartInstance))
					if curTargetVA != 0 {
						rtHasDraws[curTargetVA] = true
						if crt := h.RTCache[curTargetVA]; crt != nil {
							crt.hasContent = true
						}
					} else {
						bbDrawnThisFrame = true
					}
				}
					if !yuvRenderedThisFrame && h.lastYUVTargetVA != 0 {
						h.framesSinceYUV++
						// Pendant la lecture vidéo Bink2 (boot <= 10 draws OU vidéo d'intro en mode UI-only sans texte Scaleform),
						// si un PresentX tombe entre deux trames YUV, garder la dernière image vidéo affichée (0 clignotement noir).
						uiHasText := false
						if uiOnly {
							for _, dd := range draws {
								if dd.IsCompute || dd.IsClear || dd.IsDepthOnly || dd.IsMesh || dd.IsDXIL {
									continue
								}
								if srt := h.RTCache[dd.TargetVA]; srt != nil && srt.width >= 3840 && srt.height >= 2160 {
									if dd.HostPSO != h.GammaCompositePSO && (dd.Indexed || dd.VertexCount != 4) {
										uiHasText = true
										break
									}
								}
							}
						}
						if (h.framesSinceYUV <= 10 && realDraws <= 10) || (uiOnly && h.framesSinceYUV <= 8 && !uiHasText) {
							skipHostPresent = true
						}
					}
				// Blit final HDR (finalRT R16G16B16A16_FLOAT) -> SwapChain BackBuffer (bb R8G8B8A8_UNORM)
				if finalRT != nil && h.BlitHDRToBBPSO != 0 && h.ReplayRootSig != 0 {
					if finalRT.state != 0xC0 {
						brB1 := d3d12ResourceBarrier{Resource: finalRT.res, Subresource: 0xFFFFFFFF, StateBefore: finalRT.state, StateAfter: 0xC0 /* ALL_SHADER_RESOURCE */}
						_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brB1)))
						finalRT.state = 0xC0
					}
					_ = comCall(h.CmdList, 30, h.ReplayRootSig)                        // SetGraphicsRootSignature
					_ = comCall(h.CmdList, 46, 1, uintptr(unsafe.Pointer(&rtv)), 0, 0) // OMSetRenderTargets(bb)
					_ = comCall(h.CmdList, 21, 1, uintptr(unsafe.Pointer(&vp)))        // RSSetViewports
					_ = comCall(h.CmdList, 22, 1, uintptr(unsafe.Pointer(&sc)))        // RSSetScissorRects
					_ = comCall(h.CmdList, 20, 4)                                      // TRIANGLELIST
					_ = comCall(h.CmdList, 25, h.BlitHDRToBBPSO)                       // SetPipelineState(BlitHDRToBBPSO)
					_ = comCall(h.CmdList, 32, 1, finalRT.srvGPU)                      // t0 = finalRT
					_ = comCall(h.CmdList, 12, 3, 1, 0, 0)                             // DrawInstanced(3, 1, 0, 0)
					brB2 := d3d12ResourceBarrier{Resource: finalRT.res, Subresource: 0xFFFFFFFF, StateBefore: 0xC0, StateAfter: 0x4 /* RENDER_TARGET */}
					_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&brB2)))
					finalRT.state = 0x4
				}
			}

			wantSnap := false
			h.pending3DSnap = false
			h.pending3DIsLive = false
			h.pending3DIsWorld = false
			dumpSnap := os.Getenv("ASTRAL_DUMP_FRAME") == "1"
			snap3D := os.Getenv("ASTRAL_3D_SCREENSHOT") == "1"
			if snap3D && yuvRenderedThisFrame && h.yuvFrameCount == 60 && h.ReadbackBuf != 0 && h.ReadbackPtr != 0 {
				h.pending3DSnap = true
				h.lastSnap3D = 60000
			}
			if snap3D && len(draws) >= 80 && h.ReadbackBuf != 0 && h.ReadbackPtr != 0 {
				h.scene3DCount++
				if !yuvRenderedThisFrame {
					h.live3DCount++
					if len(draws) >= 2000 {
						h.world3DCount++
						if h.world3DCount == 5 || h.world3DCount == 25 || h.world3DCount == 60 ||
							(os.Getenv("ASTRAL_UI_TRACE") == "1" && (h.world3DCount%60 == 0 && h.world3DCount <= 1200)) {
							h.pending3DSnap = true
							h.pending3DIsWorld = true
							h.lastSnap3D = h.world3DCount
						}
					} else if h.live3DCount == 1 || h.live3DCount == 10 || h.live3DCount == 30 {
						h.pending3DSnap = true
						h.pending3DIsLive = true
						h.lastSnap3D = h.live3DCount
					}
				} else if h.scene3DCount == 15 || h.scene3DCount == 75 ||
					(os.Getenv("ASTRAL_UI_TRACE") == "1" && (h.scene3DCount%30 == 0 && h.scene3DCount <= 1500)) {
					h.pending3DSnap = true
					h.lastSnap3D = h.scene3DCount
				}
				if os.Getenv("ASTRAL_UI_TRACE") == "1" && !h.pending3DSnap {
					// Capture dense pendant la séquence du logo GTA VI (yuvFrame 550..630)
					if yuvRenderedThisFrame && h.yuvFrameCount >= 550 && h.yuvFrameCount <= 635 && h.yuvFrameCount%10 == 0 {
						h.pending3DSnap = true
						h.pending3DIsWorld = false
						h.pending3DIsLive = false
						h.lastSnap3D = 70000 + h.yuvFrameCount
					}
					// Détecte TOUT dessin Scaleform texte/crédits/sous-titres (indexé ou != 4 sommets) sur 0x1053E30000
					uiTextDraws := 0
					for _, dd := range draws {
						if dd.IsCompute || dd.IsClear || dd.IsDepthOnly || dd.IsMesh || dd.IsDXIL {
							continue
						}
						if srt := h.RTCache[dd.TargetVA]; srt != nil && srt.width >= 3840 && srt.height >= 2160 {
							if dd.HostPSO != h.GammaCompositePSO && (dd.Indexed || dd.VertexCount != 4) {
								uiTextDraws++
							}
						}
					}
					if uiTextDraws > 0 && h.scene3DCount%10 == 0 {
						h.pending3DSnap = true
						h.pending3DIsWorld = false
						h.pending3DIsLive = false
						h.lastSnap3D = 80000 + h.scene3DCount
					}
				}
				if h.pending3DSnap && os.Getenv("ASTRAL_UI_TRACE") == "1" {
					bbStr := ""
					bbCnt := 0
					ui4kStr := ""
					ui4kCnt := 0
					for idxD, dd := range draws {
						if dd.IsCompute || dd.IsClear || dd.IsDepthOnly || dd.IsMesh {
							continue
						}
						if dd.TargetVA != 0 && dd.TargetVA != presentVA {
							if srt := h.RTCache[dd.TargetVA]; srt != nil && srt.width >= 3840 && srt.height >= 2160 && ui4kCnt < 25 {
								var sw, sh uint32
								if srvRT := h.RTCache[dd.SRVGuestVA]; srvRT != nil {
									sw, sh = srvRT.width, srvRT.height
								} else if dd.SRVTex != nil {
									sw, sh = dd.SRVTex.Width, dd.SRVTex.Height
								}
								if ui4kStr != "" {
									ui4kStr += " | "
								}
								ui4kStr += fmt.Sprintf("i=%d(tgt=0x%X,v=%d,idx=%v,dxil=%v,pso=0x%X,srv=0x%X[%dx%d])",
									idxD, dd.TargetVA, dd.VertexCount, dd.Indexed, dd.IsDXIL, dd.HostPSO, dd.SRVGuestVA, sw, sh)
								ui4kCnt++
							}
							continue
						}
						if bbCnt < 25 {
							var sw, sh uint32
							var hc bool
							if srt := h.RTCache[dd.SRVGuestVA]; srt != nil {
								sw, sh, hc = srt.width, srt.height, srt.hasContent
							} else if dd.SRVTex != nil {
								sw, sh = dd.SRVTex.Width, dd.SRVTex.Height
							}
							if bbStr != "" {
								bbStr += " | "
							}
							bbStr += fmt.Sprintf("i=%d(v=%d,idx=%v,dxil=%v,pso=0x%X,srv=0x%X[%dx%d,hc=%v])",
								idxD, dd.VertexCount, dd.Indexed, dd.IsDXIL, dd.HostPSO, dd.SRVGuestVA, sw, sh, hc)
							bbCnt++
						}
					}
					slog.Info("ASTRAL_UI_TRACE",
						"snap", h.lastSnap3D, "isWorld", h.pending3DIsWorld, "isLive", h.pending3DIsLive,
						"yuv", yuvRenderedThisFrame, "yuvFrame", h.yuvFrameCount,
						"presentVA", fmt.Sprintf("0x%X", presentVA), "lastYUV", fmt.Sprintf("0x%X", h.lastYUVTargetVA),
						"bbDraws", bbStr,
						"ui4kDraws", ui4kStr)
				}
			}
			if (dumpSnap && h.ReadbackBuf != 0 && h.ReadbackPtr != 0 && h.introReached) || h.pending3DSnap {
				if !h.pending3DSnap {
					h.introFrameCount++
				}
				if h.pending3DSnap || h.introFrameCount == 1 || h.introFrameCount == 90 {
					wantSnap = true
					bSnap1 := d3d12ResourceBarrier{Resource: bb, Subresource: 0xFFFFFFFF, StateBefore: 0x4 /* RENDER_TARGET */, StateAfter: 0x800 /* COPY_SOURCE */}
					_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&bSnap1)))
					dstLoc := d3d12TextureCopyLocation{
						Resource: h.ReadbackBuf,
						Type:     1, // PLACED_FOOTPRINT
						Format:   28,
						Width:    h.Width,
						Height:   h.Height,
						Depth:    1,
						RowPitch: h.ReadbackPitch,
					}
					srcLoc := d3d12TextureCopyLocation{Resource: bb, Type: 0 /* SUBRESOURCE_INDEX */}
					_ = comCall(h.CmdList, 16, uintptr(unsafe.Pointer(&dstLoc)), 0, 0, 0, uintptr(unsafe.Pointer(&srcLoc)), 0)
					bSnap2 := d3d12ResourceBarrier{Resource: bb, Subresource: 0xFFFFFFFF, StateBefore: 0x800 /* COPY_SOURCE */, StateAfter: 0 /* PRESENT */}
					_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&bSnap2)))
				}
			}
			if !wantSnap {
				if skipHostPresent {
					// On met uniquement à jour les RenderTargets offscreen sans toucher au backbuffer affiché
					b2 := d3d12ResourceBarrier{Resource: bb, Subresource: 0xFFFFFFFF, StateBefore: 0x4 /* RENDER_TARGET */, StateAfter: 0 /* PRESENT */}
					_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&b2)))
					_ = comCall(h.CmdList, 9) // CommandList::Close
					lists := [1]uintptr{h.CmdList}
					_ = comCall(h.Queue, 10, 1, uintptr(unsafe.Pointer(&lists[0])))
					h.waitGPU()
					return
				}
				b2 := d3d12ResourceBarrier{Resource: bb, Subresource: 0xFFFFFFFF, StateBefore: 0x4 /* RENDER_TARGET */, StateAfter: 0 /* PRESENT */}
				_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&b2)))
			}
		}

		hrClose := comCall(h.CmdList, 9) // Close
		if int32(hrClose) < 0 {
			slog.Error("Host D3D12 CmdList::Close échoué", "hr", fmt.Sprintf("0x%08X", uint32(hrClose)), "draws", len(draws), "dispatches", len(dispatches))
		}
		lists := [1]uintptr{h.CmdList}
		_ = comCall(h.Queue, 10, 1, uintptr(unsafe.Pointer(&lists[0]))) // ExecuteCommandLists
		hrPres := comCall(h.SwapChain, 8, uintptr(syncInterval), 0)     // Present
		if int32(hrPres) < 0 {
			h.dumpDebugMessages()
			slog.Error("Host D3D12 SwapChain::Present échoué", "hr", fmt.Sprintf("0x%08X", uint32(hrPres)), "removedReason", fmt.Sprintf("0x%08X", h.DeviceRemovedReason()))
		}
		h.waitGPU()
		if h.pending3DSnap && h.ReadbackBuf != 0 && h.ReadbackPtr != 0 {
			h.pending3DSnap = false
			prefix := "astral_3d_snap"
			if h.pending3DIsWorld {
				prefix = "astral_3d_world"
			} else if h.pending3DIsLive {
				prefix = "astral_3d_live"
			}
			h.saveReadbackPNG(fmt.Sprintf("%s\\%s_%d.png", os.TempDir(), prefix, h.lastSnap3D))
			if (h.pending3DIsLive && h.lastSnap3D == 10) || (h.pending3DIsWorld && (h.lastSnap3D == 5 || h.lastSnap3D == 25 || h.lastSnap3D == 60)) {
				h.dumpNonBlackOffscreenRTs()
			}
			if h.pending3DIsWorld && h.lastSnap3D == 5 {
				activeCS := 0
				for _, cs := range dispatches {
					if cs.HostPSO != 0 {
						activeCS++
					}
				}
				meshDraws := 0
				var firstMeshTgt uint64
				var firstMeshUD [8]uint32
				for _, d := range draws {
					if d.IsCompute && d.HostPSO != 0 {
						activeCS++
					}
					if d.IsMesh && d.HostPSO != 0 {
						if meshDraws == 0 {
							firstMeshTgt = d.TargetVA
							copy(firstMeshUD[:], d.UserData[:8])
						}
						meshDraws++
					}
				}
				meshTbl0Slot := firstMeshUD[0] >> 5
				meshTbl1Slot := firstMeshUD[2] >> 5
				tbl0Hits, tbl1Hits := 0, 0
				for k := uint32(0); k < 16; k++ {
					if meshTbl0Slot+k < BindlessMaxSlots && h.BindlessHashes[meshTbl0Slot+k] != 0 {
						tbl0Hits++
					}
					if meshTbl1Slot+k < BindlessMaxSlots && h.BindlessHashes[meshTbl1Slot+k] != 0 {
						tbl1Hits++
					}
				}
				probeDesc := func(slot uint32) string {
					if slot >= BindlessMaxSlots {
						return "OOB"
					}
					hv := h.BindlessHashes[slot]
					var raw [32]byte
					var nRead uint64
					gva := GuestDescVAForHostSlot(slot)
					if gva != 0 {
						nRead = safeReadGuestPage(gva, raw[:])
					}
					if nRead >= 32 {
						w := unsafe.Slice((*uint32)(unsafe.Pointer(&raw[0])), 8)
						return fmt.Sprintf("h=%v gva=0x%X w=%08X,%08X,%08X,%08X|%08X,%08X,%08X,%08X", hv != 0, gva, w[0], w[1], w[2], w[3], w[4], w[5], w[6], w[7])
					}
					return fmt.Sprintf("h=%v gva=0x%X nRead=%d", hv != 0, gva, nRead)
				}
				slog.Info("ASTRAL_MESH_DESCS",
					"t0_86", probeDesc(meshTbl0Slot+86),
					"t0_89", probeDesc(meshTbl0Slot+89),
					"t1_0", probeDesc(meshTbl1Slot),
					"t1_2", probeDesc(meshTbl1Slot+2),
					"t1_4", probeDesc(meshTbl1Slot+4))
				meshRootVA := uint64(firstMeshUD[6]) | (uint64(firstMeshUD[7]) << 32)
				if meshRootVA < 0x100000000 {
					meshRootVA = uint64(firstMeshUD[4]) | (uint64(firstMeshUD[5]) << 32)
				}
				meshRootEntry := h.PageBufs[meshRootVA>>16]
				meshRootInMap := meshRootEntry != nil
				meshRootMapped := meshRootEntry != nil && meshRootEntry.mapped
				var meshRootFail uint8
				if meshRootEntry != nil {
					meshRootFail = meshRootEntry.failCount
				}
				var mrProbe [16]byte
				mrRead := safeReadGuestPage(meshRootVA, mrProbe[:])
				slog.Info("ASTRAL_WORLD_SUMMARY",
					"draws", len(draws), "meshDraws", meshDraws, "dispatches", len(dispatches), "activeCS", activeCS,
					"presentVA", fmt.Sprintf("0x%X", presentVA),
					"gbuf0", fmt.Sprintf("0x%X", gbufMRT0VA), "gbuf1", fmt.Sprintf("0x%X", gbufMRT1VA), "gbuf2", fmt.Sprintf("0x%X", gbufMRT2VA),
					"standin", standinDoneThisFrame,
					"firstMeshTgt", fmt.Sprintf("0x%X", firstMeshTgt),
					"firstMeshUD", fmt.Sprintf("%08X %08X %08X %08X %08X %08X %08X %08X",
						firstMeshUD[0], firstMeshUD[1], firstMeshUD[2], firstMeshUD[3],
						firstMeshUD[4], firstMeshUD[5], firstMeshUD[6], firstMeshUD[7]),
					"tbl0Hits", tbl0Hits, "tbl1Hits", tbl1Hits, "bPending", PendingBindlessCount(),
					"meshRootInMap", meshRootInMap, "meshRootMapped", meshRootMapped, "meshRootFail", meshRootFail,
					"meshRootRead", mrRead, "meshRootHex", fmt.Sprintf("%X", mrProbe[:8]),
					"ptPages", h.PageNextView, "ptPending", len(h.PageBufs), "ptUnmapped", len(h.PageUnmapped), "ptBlks", h.PageNextBlk-1)
				// Diagnostic GPU-side des IndirectArgVA (Mesh + Compute) lus directement dans PagePoolBuf VRAM DEFAULT !
				meshIndTotal, meshIndMapped, meshDirNZ := 0, 0, 0
				csIndTotal, csIndMapped := 0, 0
				type indSample struct {
					va      uint64
					tgt     uint64
					poolOff uint64
					cpuX    uint32
					cpuY    uint32
					cpuZ    uint32
				}
				var indSamples []indSample
				var csIndSamples []indSample
				seenInd := make(map[uint64]bool)
				seenCSInd := make(map[uint64]bool)
				csLogCount := 0
				for idxD, d := range draws {
					if d.IsCompute && d.HostPSO != 0 {
						if csLogCount < 12 {
							slog.Info("ASTRAL_CS_STAGE", "i", idxD, "pso", fmt.Sprintf("0x%X", d.HostPSO),
								"g", fmt.Sprintf("%d,%d,%d", d.MeshX, d.MeshY, d.MeshZ),
								"indVA", fmt.Sprintf("0x%X", d.IndirectArgVA),
								"ud", fmt.Sprintf("%08X %08X %08X %08X %08X %08X %08X %08X",
									d.UserData[0], d.UserData[1], d.UserData[2], d.UserData[3],
									d.UserData[4], d.UserData[5], d.UserData[6], d.UserData[7]))
							csLogCount++
						}
						if d.IndirectArgVA != 0 {
							csIndTotal++
							if e := h.PageBufs[d.IndirectArgVA>>16]; e != nil && e.mapped {
								csIndMapped++
								if !seenCSInd[d.IndirectArgVA] && len(csIndSamples) < 16 {
									seenCSInd[d.IndirectArgVA] = true
									csIndSamples = append(csIndSamples, indSample{
										va:      d.IndirectArgVA,
										poolOff: e.poolOff + (d.IndirectArgVA & (pageTablePageSize - 1)),
										cpuX:    d.MeshX, cpuY: d.MeshY, cpuZ: d.MeshZ,
									})
								}
							}
						}
					}
					if d.IsMesh && d.HostPSO != 0 {
						if d.IndirectArgVA != 0 {
							meshIndTotal++
							if e := h.PageBufs[d.IndirectArgVA>>16]; e != nil && e.mapped {
								meshIndMapped++
								if !seenInd[d.IndirectArgVA] && len(indSamples) < 256 {
									seenInd[d.IndirectArgVA] = true
									indSamples = append(indSamples, indSample{
										va:      d.IndirectArgVA,
										tgt:     d.TargetVA,
										poolOff: e.poolOff + (d.IndirectArgVA & (pageTablePageSize - 1)),
										cpuX:    d.MeshX, cpuY: d.MeshY, cpuZ: d.MeshZ,
									})
								}
							}
						} else if d.MeshX > 0 && d.MeshY > 0 && d.MeshZ > 0 {
							meshDirNZ++
						}
					}
				}
				var gpuSampleStr, csSampleStr string
				meshIndNZCount := 0
				csIndNZCount := 0
				allSamples := append(indSamples, csIndSamples...)
				if len(allSamples) > 0 && h.PagePoolBuf != 0 && h.ReadbackBuf != 0 && h.ReadbackPtr != 0 {
					_ = comCall(h.CmdAlloc, 8)
					_ = comCall(h.CmdList, 10, h.CmdAlloc, 0)
					br1 := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: h.PagePoolState, StateAfter: 0x800 /* COPY_SOURCE */}
					_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br1)))
					for i, s := range allSamples {
						_ = comCall(h.CmdList, 15, h.ReadbackBuf, uintptr(i*16), h.PagePoolBuf, uintptr(s.poolOff), 12)
					}
					br2 := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x800, StateAfter: h.PagePoolState}
					_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br2)))
					_ = comCall(h.CmdList, 9)
					clArr := [1]uintptr{h.CmdList}
					_ = comCall(h.Queue, 10, 1, uintptr(unsafe.Pointer(&clArr[0])))
					h.waitGPU()
					rbU32 := unsafe.Slice((*uint32)(*(*unsafe.Pointer)(unsafe.Pointer(&h.ReadbackPtr))), len(allSamples)*4)
					nzShown := 0
					for i, s := range indSamples {
						gx, gy, gz := rbU32[i*4+0], rbU32[i*4+1], rbU32[i*4+2]
						if gx > 0 {
							meshIndNZCount++
							if nzShown < 10 {
								gpuSampleStr += fmt.Sprintf("[va=0x%X tgt=0x%X gpu=(%d,%d,%d)] ", s.va, s.tgt, gx, gy, gz)
								nzShown++
							}
						} else if i < 4 {
							gpuSampleStr += fmt.Sprintf("[va=0x%X tgt=0x%X gpu=(%d,%d,%d)] ", s.va, s.tgt, gx, gy, gz)
						}
					}
					for j, s := range csIndSamples {
						i := len(indSamples) + j
						gx, gy, gz := rbU32[i*4+0], rbU32[i*4+1], rbU32[i*4+2]
						if gx > 0 {
							csIndNZCount++
						}
						if j < 10 {
							csSampleStr += fmt.Sprintf("[va=0x%X gpu=(%d,%d,%d)] ", s.va, gx, gy, gz)
						}
					}
				}
				slog.Info("ASTRAL_INDIRECT_GPU_DIAG",
					"meshIndTotal", meshIndTotal, "meshIndMapped", meshIndMapped, "meshIndChecked", len(indSamples), "meshIndNZ", meshIndNZCount,
					"meshDirNZ", meshDirNZ, "csIndTotal", csIndTotal, "csIndMapped", csIndMapped, "csIndNZ", csIndNZCount,
					"meshSamples", gpuSampleStr, "csSamples", csSampleStr)
				// Trace les Compute Shaders dont un descripteur ou RootUAV pointe dans la région 1 MiB de indSamples[0].va (ex: 0xD49401C20)
				if len(indSamples) > 0 {
					targetRegion := indSamples[0].va &^ 0xFFFFF
					hitCS := 0
					for idxD, d := range draws {
						if !d.IsCompute || d.HostPSO == 0 || hitCS >= 12 {
							continue
						}
						matchedSlot := -1
						var matchedVA uint64
						// 1. Check RootUAV/RootSRV 64-bit VAs in UserData
						for ui := 0; ui+1 < 16; ui += 2 {
							va := uint64(d.UserData[ui]) | (uint64(d.UserData[ui+1]) << 32)
							if (va &^ 0xFFFFF) == targetRegion {
								matchedSlot = -100 - ui
								matchedVA = va
								break
							}
						}
						// 2. Check descriptor tables in UserData[0,2,4,6]
						if matchedSlot == -1 {
							for ui := 0; ui < 8 && matchedSlot == -1; ui += 2 {
								if d.UserData[ui+1] != 0 || d.UserData[ui] < 32 {
									continue
								}
								baseSlot := d.UserData[ui] >> 5
								if baseSlot >= BindlessMaxSlots {
									continue
								}
								for s := uint32(0); s < 64; s++ {
									gva := GuestDescVAForHostSlot(baseSlot + s)
									if gva == 0 {
										break
									}
									var raw [32]byte
									if safeReadGuestPage(gva, raw[:]) < 32 {
										break
									}
									w := unsafe.Slice((*uint32)(unsafe.Pointer(&raw[0])), 8)
									var dva uint64
									switch w[0] {
									case 0x55415631: // UAV1
										dva = uint64(w[6]) | (uint64(w[7]) << 32)
									case 0x53525632: // SRV2
										dva = uint64(w[2]) | (uint64(w[3]) << 32)
									case 0x43425631: // CBV1
										dva = uint64(w[2]) | (uint64(w[3]) << 32)
									}
									if (dva &^ 0xFFFFF) == targetRegion {
										matchedSlot = int(s)
										matchedVA = dva
										break
									}
								}
							}
						}
						if matchedSlot != -1 {
							slog.Info("ASTRAL_CULL_CS_HIT", "i", idxD, "pso", fmt.Sprintf("0x%X", d.HostPSO),
								"g", fmt.Sprintf("%d,%d,%d", d.MeshX, d.MeshY, d.MeshZ),
								"indVA", fmt.Sprintf("0x%X", d.IndirectArgVA),
								"slot", matchedSlot, "dva", fmt.Sprintf("0x%X", matchedVA))
							hitCS++
						}
					}
					if hitCS == 0 {
						slog.Info("ASTRAL_CULL_CS_HIT", "noneForRegion", fmt.Sprintf("0x%X", targetRegion))
					}
				}
				start := len(draws) - 12
				if start < 0 {
					start = 0
				}
				for i := start; i < len(draws); i++ {
					d := draws[i]
					slog.Info("ASTRAL_WORLD_DRAW", "i", i, "pso", fmt.Sprintf("0x%X", d.HostPSO), "mesh", d.IsMesh, "tgt", fmt.Sprintf("0x%X", d.TargetVA), "srv0", fmt.Sprintf("0x%X", d.SRVGuestVA), "srv1", fmt.Sprintf("0x%X", d.ExtraSRVGuestVAs[0]), "cnt", d.VertexCount)
				}
			}
		} else if os.Getenv("ASTRAL_DUMP_FRAME") == "1" && h.ReadbackBuf != 0 && h.ReadbackPtr != 0 && (h.introFrameCount == 1 || h.introFrameCount == 90) && h.introReached {
			h.saveReadbackPNG(fmt.Sprintf("%s\\astral_intro_%d.png", os.TempDir(), h.introFrameCount))
		}
		return
	}

	_ = comCall(h.SwapChain, 8, uintptr(syncInterval), 0)
}

func (h *HostD3D12) saveReadbackPNG(path string) {
	if h.ReadbackPtr == 0 || h.Width == 0 || h.Height == 0 || h.ReadbackPitch == 0 {
		return
	}
	w, ht := int(h.Width), int(h.Height)
	pitch := int(h.ReadbackPitch)
	src := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.ReadbackPtr))), pitch*ht)
	img := image.NewRGBA(image.Rect(0, 0, w, ht))
	nonBlack := 0
	nonBlue := 0
	var minR, maxR, minG, maxG, minB, maxB byte = 255, 0, 255, 0, 255, 0
	for y := 0; y < ht; y++ {
		sRow := src[y*pitch : y*pitch+w*4]
		dRow := img.Pix[y*img.Stride : y*img.Stride+w*4]
		copy(dRow, sRow)
		for x := 0; x < w*4; x += 4 {
			r, g, b := sRow[x], sRow[x+1], sRow[x+2]
			dRow[x+3] = 255
			if r > 4 || g > 4 || b > 4 {
				nonBlack++
			}
			if r > 40 || g > 40 || b > 60 {
				nonBlue++
			}
			if r < minR {
				minR = r
			}
			if r > maxR {
				maxR = r
			}
			if g < minG {
				minG = g
			}
			if g > maxG {
				maxG = g
			}
			if b < minB {
				minB = b
			}
			if b > maxB {
				maxB = b
			}
		}
	}
	f, err := os.Create(path)
	if err == nil {
		_ = png.Encode(f, img)
		_ = f.Close()
	}
	slog.Info("ASTRAL_SCREENSHOT sauvegardée",
		"path", path,
		"w", w, "h", ht,
		"nonBlack", nonBlack,
		"bright", nonBlue,
		"rgbMin", fmt.Sprintf("%d,%d,%d", minR, minG, minB),
		"rgbMax", fmt.Sprintf("%d,%d,%d", maxR, maxG, maxB),
	)
}

func f16BitsToF32(h uint16) float32 {
	sign := uint32(h>>15) << 31
	exp := uint32((h >> 10) & 0x1F)
	mant := uint32(h & 0x3FF)
	switch exp {
	case 0:
		if mant == 0 {
			return math.Float32frombits(sign)
		}
		// Subnormal
		for mant&0x400 == 0 {
			mant <<= 1
			exp--
		}
		exp++
		mant &= 0x3FF
		return math.Float32frombits(sign | ((exp + 112) << 23) | (mant << 13))
	case 31:
		return math.Float32frombits(sign | 0x7F800000 | (mant << 13))
	default:
		return math.Float32frombits(sign | ((exp + 112) << 23) | (mant << 13))
	}
}

func (h *HostD3D12) dumpNonBlackOffscreenRTs() {
	if h.ReadbackBuf == 0 || h.ReadbackPtr == 0 || h.CmdAlloc == 0 || h.CmdList == 0 {
		return
	}
	rbCap := int((h.Width*8+255)&^255) * int(h.Height)
	if os.Getenv("ASTRAL_3D_SCREENSHOT") == "1" && rbCap < (64<<20) {
		rbCap = 64 << 20
	}
	checked, nonBlackRTs := 0, 0
	for va, rt := range h.RTCache {
		if va == 0xFFFFFFFFFFFF0001 || rt == nil || rt.res == 0 || !rt.initClear {
			continue
		}
		if checked >= 96 && va != 0x1020000000 && va != 0x101C3A0000 {
			continue
		}
		w, ht := int(rt.width), int(rt.height)
		pitch16 := int((rt.width*8 + 255) &^ 255)
		if w == 0 || ht == 0 || pitch16*ht > rbCap {
			continue
		}
		src := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.ReadbackPtr))), pitch16*ht)
		checked++
		_ = comCall(h.CmdAlloc, 8)
		_ = comCall(h.CmdList, 10, h.CmdAlloc, 0)
		oldState := rt.state
		if oldState != 0x800 {
			br1 := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: oldState, StateAfter: 0x800}
			_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br1)))
		}
		dstLoc := d3d12TextureCopyLocation{
			Resource: h.ReadbackBuf, Type: 1, Format: 10 /* R16G16B16A16_FLOAT */, Width: rt.width, Height: rt.height, Depth: 1, RowPitch: uint32(pitch16),
		}
		srcLoc := d3d12TextureCopyLocation{Resource: rt.res, Type: 0}
		_ = comCall(h.CmdList, 16, uintptr(unsafe.Pointer(&dstLoc)), 0, 0, 0, uintptr(unsafe.Pointer(&srcLoc)), 0)
		if oldState != 0x800 {
			br2 := d3d12ResourceBarrier{Resource: rt.res, Subresource: 0xFFFFFFFF, StateBefore: 0x800, StateAfter: oldState}
			_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br2)))
		}
		_ = comCall(h.CmdList, 9)
		lists := [1]uintptr{h.CmdList}
		_ = comCall(h.Queue, 10, 1, uintptr(unsafe.Pointer(&lists[0])))
		h.waitGPU()
		nb := 0
		var maxR, maxG, maxB float32
		for y := 0; y < ht; y += 4 {
			row := src[y*pitch16 : y*pitch16+w*8]
			for x := 0; x < w*8; x += 32 {
				r := f16BitsToF32(uint16(row[x]) | uint16(row[x+1])<<8)
				g := f16BitsToF32(uint16(row[x+2]) | uint16(row[x+3])<<8)
				b := f16BitsToF32(uint16(row[x+4]) | uint16(row[x+5])<<8)
				if math.IsNaN(float64(r)) || math.IsInf(float64(r), 0) {
					r = 0
				}
				if math.IsNaN(float64(g)) || math.IsInf(float64(g), 0) {
					g = 0
				}
				if math.IsNaN(float64(b)) || math.IsInf(float64(b), 0) {
					b = 0
				}
				ar, ag, ab := r, g, b
				if ar < 0 {
					ar = -ar
				}
				if ag < 0 {
					ag = -ag
				}
				if ab < 0 {
					ab = -ab
				}
				if ar > 0.0005 || ag > 0.0005 || ab > 0.0005 {
					nb++
				}
				if ar > maxR {
					maxR = ar
				}
				if ag > maxG {
					maxG = ag
				}
				if ab > maxB {
					maxB = ab
				}
			}
		}
		if nb > 0 {
			nonBlackRTs++
			outPath := fmt.Sprintf("%s\\astral_rt_%X.png", os.TempDir(), va)
			img := image.NewNRGBA(image.Rect(0, 0, w, ht))
			scale := float32(1.0)
			peak := maxR
			if maxG > peak {
				peak = maxG
			}
			if maxB > peak {
				peak = maxB
			}
			// Auto-exposition pour visualiser les RTs HDR très faibles (< 0.1) dans les captures debug
			if peak > 0.0005 && peak < 0.15 {
				scale = 0.85 / peak
			}
			toByte := func(v float32) byte {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					return 0
				}
				if v < 0 {
					v = -v
				}
				v *= scale
				if v > 1 {
					v = 1
				}
				return byte(v * 255)
			}
			for y := 0; y < ht; y++ {
				row := src[y*pitch16 : y*pitch16+w*8]
				dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
				for x := 0; x < w; x++ {
					o := x * 8
					dst[x*4+0] = toByte(f16BitsToF32(uint16(row[o]) | uint16(row[o+1])<<8))
					dst[x*4+1] = toByte(f16BitsToF32(uint16(row[o+2]) | uint16(row[o+3])<<8))
					dst[x*4+2] = toByte(f16BitsToF32(uint16(row[o+4]) | uint16(row[o+5])<<8))
					dst[x*4+3] = 255
				}
			}
			if f, err := os.Create(outPath); err == nil {
				_ = png.Encode(f, img)
				_ = f.Close()
			}
			slog.Info("ASTRAL_RT_NONBLACK", "va", fmt.Sprintf("0x%X", va), "sampleNB", nb, "maxF32", fmt.Sprintf("%.4f,%.4f,%.4f", maxR, maxG, maxB), "path", outPath)
		}
	}
	slog.Info("ASTRAL_RT_SCAN", "checked", checked, "nonBlackRTs", nonBlackRTs, "totalRTs", len(h.RTCache))
}

func (h *HostD3D12) dumpDebugMessages() {
	if h == nil || h.Device == 0 || os.Getenv("ASTRAL_D3D12_DEBUG") != "1" {
		return
	}
	var iq uintptr
	if int32(comCall(h.Device, 0, uintptr(unsafe.Pointer(&guidID3D12InfoQueue[0])), uintptr(unsafe.Pointer(&iq)))) < 0 || iq == 0 {
		return
	}
	defer comCall(iq, 2) // Release
	// ID3D12InfoQueue : ClearStoredMessages=4, GetMessage=5, GetNumStoredMessages=8
	n := uint64(comCall(iq, 8))
	start := uint64(0)
	if n > 12 {
		start = n - 12
	}
	for i := start; i < n; i++ {
		var sz uintptr
		_ = comCall(iq, 5, uintptr(i), 0, uintptr(unsafe.Pointer(&sz)))
		if sz == 0 || sz > 16384 {
			continue
		}
		buf := make([]byte, sz)
		if int32(comCall(iq, 5, uintptr(i), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&sz)))) >= 0 && len(buf) >= 32 {
			// D3D12_MESSAGE : { Category u32 (+0), Severity u32 (+4), ID u32 (+8), _pad u32 (+12), pDescription ptr (+16), DescriptionByteLength size_t (+24) }
			pDesc := *(*uintptr)(unsafe.Pointer(&buf[16]))
			dLen := *(*uintptr)(unsafe.Pointer(&buf[24]))
			if pDesc != 0 && dLen > 0 && dLen < 4096 {
				msg := string(unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&pDesc))), dLen))
				slog.Error("D3D12_DEBUG", "msg", msg)
			}
		}
	}
	_ = comCall(iq, 4) // ClearStoredMessages
}

// Present présente la trame courante sur la SwapChain DXGI hôte.
func (h *HostD3D12) Present(syncInterval uint32) {
	h.PresentClear(syncInterval, [4]float32{0.04, 0.05, 0.09, 1.0}, 0, nil, 0, 0, 0, nil)
}

var procGetForegroundWin = syscall.NewLazyDLL("user32.dll").NewProc("GetForegroundWindow")

// IsWindowFocused retourne true si la fenêtre Astral est actuellement au premier plan (focus Windows).
func IsWindowFocused() bool {
	hostMu.Lock()
	h := hostInstance
	hostMu.Unlock()
	if h == nil || h.HWND == 0 {
		return true
	}
	fg, _, _ := procGetForegroundWin.Call()
	return fg == h.HWND
}

// PresentHost présente la trame courante sur l'instance globale HostD3D12 si active.
func PresentHost(syncInterval uint32) {
	hostMu.Lock()
	h := hostInstance
	hostMu.Unlock()
	if h != nil {
		h.Present(syncInterval)
	}
}

// PresentHostFrame présente une trame avec couleur de clear, adresse du backbuffer invité, framebuffer optionnel, Dispatches Compute et DrawInstanced.
func PresentHostFrame(syncInterval uint32, clearColor [4]float32, presentVA uint64, srcRGBA []byte, srcW, srcH, srcPitch uint32, dispatches []HostDispatchPass, draws ...HostDrawPass) {
	hostMu.Lock()
	h := hostInstance
	hostMu.Unlock()
	if h != nil {
		h.PresentClear(syncInterval, clearColor, presentVA, srcRGBA, srcW, srcH, srcPitch, dispatches, draws...)
	}
}

type hostDSVEntry struct {
	res    uintptr
	dsvCPU uintptr
	w, h   uint32
	state  uint32
}

// ensureHostDSVEntry retourne une entrée DepthStencilView R32_TYPELESS (DSV=D32_FLOAT, SRV=R32_FLOAT)
// aux dimensions exactes (w, h) afin que OMSetRenderTargets et Deferred Lighting partagent la même profondeur.
func (h *HostD3D12) ensureHostDSVEntry(w, ht uint32) *hostDSVEntry {
	if h.Device == 0 || h.DSVHeap == 0 || h.DSVCPU == 0 {
		return nil
	}
	if w == 0 || ht == 0 || (w == h.Width && ht == h.Height) || w > 3840 || ht > 2160 {
		return h.DefaultDSV
	}
	if h.DSVCache == nil {
		h.DSVCache = make(map[uint64]*hostDSVEntry)
	}
	key := (uint64(w) << 32) | uint64(ht)
	if e, ok := h.DSVCache[key]; ok && e != nil {
		return e
	}
	if h.NextDSVSlot >= 64 || h.DSVStride == 0 {
		return h.DefaultDSV
	}
	defHeap := d3d12HeapProperties{Type: 1 /* DEFAULT */, CreationNodeMask: 1, VisibleNodeMask: 1}
	depthDesc := d3d12ResourceDesc{
		Dimension:        3, // TEXTURE2D
		Width:            uint64(w),
		Height:           ht,
		DepthOrArraySize: 1,
		MipLevels:        1,
		Format:           39, // DXGI_FORMAT_R32_TYPELESS (DSV=D32_FLOAT + SRV=R32_FLOAT)
		SampleCount:      1,
		Layout:           0,   // UNKNOWN
		Flags:            0x2, // D3D12_RESOURCE_FLAG_ALLOW_DEPTH_STENCIL
	}
	type d3d12ClearValueDS struct {
		Format  uint32
		Depth   float32
		Stencil uint8
		_pad    [11]byte
	}
	type d3d12DSVDesc struct {
		Format        uint32
		ViewDimension uint32
		Flags         uint32
		MipSlice      uint32
	}
	optClr := d3d12ClearValueDS{Format: 40, Depth: 0.0, Stencil: 0}
	var res uintptr
	if int32(comCall(h.Device, 27, uintptr(unsafe.Pointer(&defHeap)), 0, uintptr(unsafe.Pointer(&depthDesc)), 0x10 /* DEPTH_WRITE */, uintptr(unsafe.Pointer(&optClr)), uintptr(unsafe.Pointer(&guidID3D12Resource[0])), uintptr(unsafe.Pointer(&res)))) < 0 || res == 0 {
		return h.DefaultDSV
	}
	slot := h.NextDSVSlot
	h.NextDSVSlot++
	dsvCPU := h.DSVCPU + uintptr(slot)*h.DSVStride
	dsvDesc := d3d12DSVDesc{Format: 40 /* D32_FLOAT */, ViewDimension: 3 /* TEXTURE2D */}
	_ = comCall(h.Device, 21, res, uintptr(unsafe.Pointer(&dsvDesc)), dsvCPU) // CreateDepthStencilView
	e := &hostDSVEntry{res: res, dsvCPU: dsvCPU, w: w, h: ht, state: 0x10}
	h.DSVCache[key] = e
	return e
}

// clearDSV appelle ID3D12GraphicsCommandList::ClearDepthStencilView (vtable slot 47)
// en plaçant le float32 Depth dans XMM3 conformément à l'ABI Windows x64, sur la pile système g0.
func (h *HostD3D12) clearDSV(dsvCPU uintptr, depth float32) {
	if h.CmdList == 0 || dsvCPU == 0 {
		return
	}
	clearDSVTrampOnce.Do(func() {
		addr, _, _ := procVirtualAllocHost.Call(0, 4096, 0x3000 /* MEM_COMMIT|MEM_RESERVE */, 0x40 /* PAGE_EXECUTE_READWRITE */)
		if addr != 0 {
			// movd xmm3, r9d ; mov rax, [rcx] ; mov rax, [rax + 47*8] ; jmp rax
			code := [17]byte{
				0x66, 0x41, 0x0F, 0x6E, 0xD9,
				0x48, 0x8B, 0x01,
				0x48, 0x8B, 0x80, 0x78, 0x01, 0x00, 0x00,
				0xFF, 0xE0,
			}
			dst := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), len(code))
			copy(dst, code[:])
			clearDSVTrampPtr = addr
		}
	})
	if clearDSVTrampPtr == 0 {
		return
	}
	// RCX=CmdList, RDX=dsvCPU, R8=1(D3D12_CLEAR_FLAG_DEPTH), R9->XMM3=depth, [RSP+40]=0(Stencil), [RSP+48]=0(NumRects), [RSP+56]=0(pRects)
	_, _, _ = syscall.SyscallN(clearDSVTrampPtr, h.CmdList, dsvCPU, 1, uintptr(math.Float32bits(depth)), 0, 0, 0)
}
