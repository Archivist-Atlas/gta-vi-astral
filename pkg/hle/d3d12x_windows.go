//go:build windows

package hle

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/Archivist-Atlas/gta-vi-astral/pkg/gpu"
	"github.com/Archivist-Atlas/gta-vi-astral/pkg/shader"
)

func buildFullscreenCompositeVS(psC *shader.Container) string {
	var inputs []shader.SigElement
	if psC != nil {
		if p, ok := psC.Part(shader.FourCCISG1); ok {
			inputs, _ = shader.ParseSignature(p.Data)
		}
	}
	var b strings.Builder
	b.WriteString("struct StageOut {\n")
	if len(inputs) == 0 {
		b.WriteString("    float4 pos : SV_Position;\n    float2 uv0 : TEXCOORD0;\n};\n")
		b.WriteString("StageOut VSMain(uint id : SV_VertexID) {\n    StageOut o;\n    float2 uv = float2((id << 1) & 2, id & 2);\n    o.pos = float4(uv * float2(2.0, -2.0) + float2(-1.0, 1.0), 0.0, 1.0);\n    o.uv0 = uv;\n    return o;\n}\n")
		return b.String()
	}
	for idx, el := range inputs {
		b.WriteString(fmt.Sprintf("    %s out%d : %s;\n", el.HLSLType(), idx, el.HLSLSemantic()))
	}
	b.WriteString("};\nStageOut VSMain(uint id : SV_VertexID) {\n    StageOut o;\n    float2 uv = float2((id << 1) & 2, id & 2);\n")
	for idx, el := range inputs {
		if strings.EqualFold(el.SemanticName, "SV_Position") {
			b.WriteString(fmt.Sprintf("    o.out%d = float4(uv * float2(2.0, -2.0) + float2(-1.0, 1.0), 0.0, 1.0);\n", idx))
		} else {
			switch el.ComponentCount() {
			case 1:
				b.WriteString(fmt.Sprintf("    o.out%d = uv.x;\n", idx))
			case 2:
				b.WriteString(fmt.Sprintf("    o.out%d = uv;\n", idx))
			case 3:
				b.WriteString(fmt.Sprintf("    o.out%d = float3(uv, 0.0);\n", idx))
			default:
				b.WriteString(fmt.Sprintf("    o.out%d = float4(uv, 0.0, 1.0);\n", idx))
			}
		}
	}
	b.WriteString("    return o;\n}\n")
	return b.String()
}

type gfxPSOKey struct {
	vsHash   [16]byte
	psHash   [16]byte
	hasPS    bool
	blendKey uint64
	ilKey    uint64
}

type compiledGfxEntry struct {
	hostPSO    uintptr
	isDXIL     bool
	vsCBSlot   uint32
	psCBSlot   uint32
	psSRVSlots [4]uint32
	psSRVCount int
}

func makeGfxPSOKey(gp *guestPSO) gfxPSOKey {
	var bKey uint64
	if gp.blend != nil {
		var en uint64
		if gp.blend.BlendEnable {
			en = 1
		}
		bKey = en |
			(uint64(gp.blend.SrcBlend) << 1) |
			(uint64(gp.blend.DestBlend) << 8) |
			(uint64(gp.blend.BlendOp) << 15) |
			(uint64(gp.blend.SrcBlendAlpha) << 20) |
			(uint64(gp.blend.DestBlendAlpha) << 27) |
			(uint64(gp.blend.BlendOpAlpha) << 34) |
			(uint64(gp.blend.WriteMask) << 40) | (1 << 63)
	}
	var ilKey uint64 = 14695981039346656037
	for _, el := range gp.inputElems {
		for i := 0; i < len(el.SemanticName); i++ {
			ilKey ^= uint64(el.SemanticName[i])
			ilKey *= 1099511628211
		}
		ilKey ^= uint64(el.SemanticIndex) | (uint64(el.Format) << 8) | (uint64(el.InputSlot) << 16) | (uint64(el.AlignedByteOffset) << 24)
		ilKey *= 1099511628211
	}
	return gfxPSOKey{
		vsHash:   gp.vsHash,
		psHash:   gp.psHash,
		hasPS:    gp.hasPS,
		blendKey: bKey,
		ilKey:    ilKey,
	}
}

type guestPSO struct {
	vsHash     [16]byte
	psHash     [16]byte
	csHash     [16]byte
	asHash     [16]byte
	msHash     [16]byte
	hasVS      bool
	hasPS      bool
	hasCS      bool
	hasAS      bool
	hasMS      bool
	isDXIL     bool
	blend      *gpu.HostBlendState
	inputElems []gpu.HostInputElement
	vsCBSlot   uint32
	psCBSlot   uint32
	psSRVSlots [4]uint32
	psSRVCount int
	hostPSO    uintptr
	failReason string
	compiled   atomic.Bool
}

// cmdListState isole l'état d'enregistrement de chaque ID3D12GraphicsCommandListX :
// GTA VI enregistre 10+ listes en parallèle sur des threads workers, un état global
// provoquait l'écrasement croisé des PSO, RTV, VB, CBV et SRV entre listes !
type cmdListState struct {
	gfxGuestPSO  *guestPSO
	meshGuestPSO *guestPSO
	csGuestPSO   *guestPSO
	hostPSO      uintptr
	isDXIL       bool
	hostCSPSO    uintptr
	hostMeshPSO  uintptr
	vbVA         uintptr
	vbSize       uint32
	vbStride     uint32
	extraVBs     [3]struct {
		va     uintptr
		size   uint32
		stride uint32
	}
	ibVA        uintptr
	ibSize      uint32
	ibFormat    uint32
	topology    uint32
	rtvCount    uint32
	rtvVA       uint64
	rtvW        uint32
	rtvH        uint32
	extraRTVVAs [3]uint64
	hasDSV      bool
	dsvVA       uint64
	rootVA      uintptr
	rootSize    uint32
	csRootVA    uintptr
	csRootSize  uint32
	gfxRootSig  uintptr
	csRootSig   uintptr
	gfxUserData [64]uint32
	csUserData  [64]uint32
	cbSlot      uint32
	psCBSlot    uint32
	psSRVSlots  [4]uint32
	psSRVCount  int
	cbvSlots    [16]struct {
		va   uintptr
		size uint32
	}
	srvSlots [16]*gpu.HostTextureUpload
	srvVA    uint64
	srvTex   *gpu.HostTextureUpload
}

type fenceWaiter struct {
	val   uint64
	event uintptr
}

type cmdSigDesc struct {
	byteStride uint32
	kind       uint32 // 0=DRAW, 1=DRAW_INDEXED, 2=DISPATCH
	argOffset  uint32
	valid      bool
}

var k32SetEvent = k32.NewProc("SetEvent")

type winMemBasicInfo struct {
	BaseAddress       uintptr
	AllocationBase    uintptr
	AllocationProtect uint32
	PartitionId       uint16
	_pad0             uint16
	RegionSize        uintptr
	State             uint32
	Protect           uint32
	Type              uint32
	_pad1             uint32
}

type cachedMemRange struct {
	base atomic.Uint64
	end  atomic.Uint64
}

var (
	readableRanges [64]cachedMemRange
	readableNext   atomic.Uint32
)

// guestReadableLen retourne le nombre d'octets lisibles contigus (jusqu'à maxSz) à partir de addr.
// Utilise un cache lock-free de 64 régions MEM_COMMIT (>= 64 KiB) pour éviter des millions de VirtualQuery/s
// sur les heaps de descripteurs et buffers indirects de GTA VI (2 000 ms/trame -> < 5 ms/trame).
func guestReadableLen(addr uintptr, maxSz uint64) uint64 {
	if addr < 0x10000 || addr >= 0x800000000000 || maxSz == 0 {
		return 0
	}
	uAddr := uint64(addr)
	uEnd := uAddr + maxSz
	for i := range readableRanges {
		b := readableRanges[i].base.Load()
		if b != 0 && uAddr >= b {
			if e := readableRanges[i].end.Load(); uEnd <= e {
				return maxSz
			}
		}
	}
	targetEnd := addr + uintptr(maxSz)
	cur := addr
	for steps := 0; cur < targetEnd && steps < 512; steps++ {
		var mbi winMemBasicInfo
		r, _, _ := k32VirtualQuery.Call(cur, uintptr(unsafe.Pointer(&mbi)), unsafe.Sizeof(mbi))
		if r == 0 || mbi.State != 0x1000 /* MEM_COMMIT */ {
			break
		}
		prot := mbi.Protect & 0xFF
		if prot == 0x01 /* NOACCESS */ || mbi.Protect&0x100 /* PAGE_GUARD */ != 0 {
			break
		}
		end := mbi.BaseAddress + mbi.RegionSize
		if end <= cur {
			break
		}
		if mbi.RegionSize >= 4096 {
			idx := readableNext.Add(1) & 63
			readableRanges[idx].base.Store(uint64(mbi.BaseAddress))
			readableRanges[idx].end.Store(uint64(end))
		}
		cur = end
	}
	if cur >= targetEnd {
		return maxSz
	}
	return uint64(cur - addr)
}

func isGuestReadable(addr uintptr, sz uint64) bool {
	return guestReadableLen(addr, sz) >= sz
}

func isGuestWritable(addr uintptr, sz uint64) bool {
	if addr < 0x10000 || sz == 0 {
		return false
	}
	targetEnd := addr + uintptr(sz)
	if targetEnd < addr {
		return false
	}
	type memoryBasicInfo struct {
		BaseAddress       uintptr
		AllocationBase    uintptr
		AllocationProtect uint32
		PartitionID       uint16
		_pad0             uint16
		RegionSize        uintptr
		State             uint32
		Protect           uint32
		Type              uint32
		_pad1             uint32
	}
	cur := addr
	for cur < targetEnd {
		var mbi memoryBasicInfo
		r, _, _ := k32VirtualQuery.Call(cur, uintptr(unsafe.Pointer(&mbi)), unsafe.Sizeof(mbi))
		if r == 0 || mbi.State != 0x1000 /* MEM_COMMIT */ {
			return false
		}
		prot := mbi.Protect & 0xFF
		writable := prot == 0x04 /* RW */ || prot == 0x08 /* WRITECOPY */ || prot == 0x40 /* ERW */ || prot == 0x80 /* EWC */
		if !writable || mbi.Protect&0x100 /* PAGE_GUARD */ != 0 {
			return false
		}
		end := mbi.BaseAddress + mbi.RegionSize
		if end <= cur {
			return false
		}
		cur = end
	}
	return true
}

type pendingListOp struct {
	kind  uint8 // 0=Write32, 1=Write64, 2=CopyMem
	dst   uintptr
	src   uintptr
	val   uint64
	flags uint32
	size  uint64
}

type guestHeapInfo struct {
	baseAddr      uintptr
	heapType      uint32
	numDescs      uint32
	shaderVisible bool
}

// d3d12xState centralise les objets COM Xbox Series D3D12.X créés pendant le boot.
type d3d12xState struct {
	mu           sync.Mutex
	deviceObj    uintptr
	nextHeapBase atomic.Uint64
	nextGPUAddr  atomic.Uint64
	fenceWaiters map[uintptr][]fenceWaiter
	heapBases    map[uintptr]uint64
	heapInfos    map[uintptr]guestHeapInfo
	// Toujours conserver le plus grand heap CBV/SRV/UAV shader-visible (le heap 3D principal)
	// pour éviter qu'une liste de commandes HUD (4 096 descripteurs) n'écrase le heap 3D à la fin de la trame !
	primaryBindlessBase     uintptr
	primaryBindlessCount    uint32
	activeBindlessHeapBase  uintptr
	activeBindlessHeapCount uint32
	resGPUAddrs             map[uintptr]uint64
	resDescs                map[uintptr]xgResourceDesc
	rtvResources            map[uintptr]uintptr
	cmdSigs                 map[uintptr]cmdSigDesc
	rootSigOffsets          map[uintptr][]uint32
	psos                    map[uintptr]*guestPSO
	dxbcBlobs               map[[16]byte][]byte
	gfxPSOCache             map[gfxPSOKey]compiledGfxEntry
	csPSOCache              map[[16]byte]uintptr
	meshPSOCache            map[[32]byte]compiledGfxEntry
	gfxInFlight             map[gfxPSOKey]struct{}
	csInFlight              map[[16]byte]struct{}
	meshInFlight            map[[32]byte]struct{}
	uniqueVS                map[[16]byte]struct{}
	uniquePS                map[[16]byte]struct{}
	uniqueMS                map[[16]byte]struct{}
	uniqueCS                map[[16]byte]struct{}
	listStates              map[uintptr]*cmdListState
	frameDispatches         []gpu.HostDispatchPass
	frameDraws              []gpu.HostDrawPass
	listDraws               map[uintptr][]gpu.HostDrawPass
	listOps                 map[uintptr][]pendingListOp
	frameTexCache           map[uint64]*gpu.HostTextureUpload
	yuvPlanePool            map[uint64][]byte
	rtvSeenVAs              map[uint64]bool
	lastClearColor          [4]float32
	hasClearColor           bool
	queuesCreated           atomic.Int64
	listsCreated            atomic.Int64
	fencesCreated           atomic.Int64
	heapsCreated            atomic.Int64
	resCreated              atomic.Int64
	psoCreated              atomic.Int64
	gfxPSOCreated           atomic.Int64
	meshPSOCreated          atomic.Int64
	csPSOCreated            atomic.Int64
	compiledGfx             atomic.Int64
	compiledMesh            atomic.Int64
	compiledCS              atomic.Int64
	gfxCacheHits            atomic.Int64
	csCacheHits             atomic.Int64
	meshCacheHits           atomic.Int64
	execListsCount          atomic.Uint64
	drawCalls               atomic.Uint64
	dispatchCalls           atomic.Uint64
	clearRTVCalls           atomic.Uint64
	profDrawNs              atomic.Int64
	profIndirectNs          atomic.Int64
	profSetRootNs           atomic.Int64
	profSetPSONs            atomic.Int64
	profExecNs              atomic.Int64
	profCopyNs              atomic.Int64
	profWaitFrameNs         atomic.Int64
	profBindlessNs          atomic.Int64
	profPresentNs           atomic.Int64
}

func (st *d3d12xState) getListStateLocked(cmdList uintptr) *cmdListState {
	ls := st.listStates[cmdList]
	if ls == nil {
		ls = &cmdListState{}
		st.listStates[cmdList] = ls
	}
	return ls
}

func newD3D12XDevice() uintptr {
	st := &d3d12xState{
		fenceWaiters:   make(map[uintptr][]fenceWaiter),
		heapBases:      make(map[uintptr]uint64),
		heapInfos:      make(map[uintptr]guestHeapInfo),
		resGPUAddrs:    make(map[uintptr]uint64),
		resDescs:       make(map[uintptr]xgResourceDesc),
		rtvResources:   make(map[uintptr]uintptr),
		cmdSigs:        make(map[uintptr]cmdSigDesc),
		rootSigOffsets: make(map[uintptr][]uint32),
		psos:           make(map[uintptr]*guestPSO),
		dxbcBlobs:      make(map[[16]byte][]byte),
		gfxPSOCache:    make(map[gfxPSOKey]compiledGfxEntry),
		csPSOCache:     make(map[[16]byte]uintptr),
		meshPSOCache:   make(map[[32]byte]compiledGfxEntry),
		gfxInFlight:    make(map[gfxPSOKey]struct{}),
		csInFlight:     make(map[[16]byte]struct{}),
		meshInFlight:   make(map[[32]byte]struct{}),
		uniqueVS:       make(map[[16]byte]struct{}),
		uniquePS:       make(map[[16]byte]struct{}),
		uniqueMS:       make(map[[16]byte]struct{}),
		uniqueCS:       make(map[[16]byte]struct{}),
		listStates:     make(map[uintptr]*cmdListState),
		listDraws:      make(map[uintptr][]gpu.HostDrawPass),
		listOps:        make(map[uintptr][]pendingListOp),
		frameTexCache:  make(map[uint64]*gpu.HostTextureUpload),
		yuvPlanePool:   make(map[uint64][]byte),
		rtvSeenVAs:     make(map[uint64]bool),
		lastClearColor: [4]float32{0.04, 0.05, 0.09, 1.0},
	}
	st.nextHeapBase.Store(0x0000100000000000)
	st.nextGPUAddr.Store(0x0000200000000000)

	gpuTrace := os.Getenv("ASTRAL_GPU_TRACE") == "1"
	dumpFrame := os.Getenv("ASTRAL_DUMP_FRAME") == "1"
	var introDumped atomic.Bool
	var nextScreenDumped atomic.Bool
	var scene3DFrames atomic.Uint64
	var listSlotHits [160]atomic.Uint64

	cbOK := syscall.NewCallback(func() uintptr { return hresultOK })
	cbOne := syscall.NewCallback(func() uintptr { return 1 })
	cbGetDevice := syscall.NewCallback(func(this, iid, outPtr uintptr) uintptr {
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = st.deviceObj
		}
		return hresultOK
	})

	// --- Objets DXGI (IDXGIDevice -> IDXGIAdapter -> IDXGIFactory / IDXGIOutput) ---
	dxgiOutputObj := NewCOMObject("IDXGIOutput", 24, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK,
		7: syscall.NewCallback(func(this, outDesc uintptr) uintptr { // GetDesc (DXGI_OUTPUT_DESC)
			if outDesc != 0 {
				// DesktopCoordinates = {0, 0, 1920, 1080}, AttachedToDesktop = 1
				b := unsafe.Slice((*byte)(osPtr(outDesc)), 96)
				for i := range b {
					b[i] = 0
				}
				*(*int32)(osPtr(outDesc + 64 + 8)) = 1920
				*(*int32)(osPtr(outDesc + 64 + 12)) = 1080
				*(*int32)(osPtr(outDesc + 80)) = 1
			}
			return hresultOK
		}),
		21: syscall.NewCallback(func(this, format, flags, countPtr, outModes uintptr) uintptr { // GetDisplayModeList (0xA8)
			if countPtr == 0 {
				return hresultInvalidArg
			}
			if outModes == 0 {
				*(*uint32)(osPtr(countPtr)) = 1
				return hresultOK
			}
			if *(*uint32)(osPtr(countPtr)) < 1 {
				return 0x887A0003 // DXGI_ERROR_MORE_DATA
			}
			*(*uint32)(osPtr(countPtr)) = 1
			// Mode (32 octets) : 1920x1080 @ 60/1 Hz, progressive (cohérent avec GetDesc)
			m := unsafe.Slice((*uint32)(osPtr(outModes)), 8)
			m[0], m[1], m[2], m[3], m[4], m[5], m[6], m[7] = 1920, 1080, 60, 1, uint32(format), 1, 0, 0
			return hresultOK
		}),
	})
	dxgiFactoryObj := NewCOMObject("IDXGIFactory", 32, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK,
	})
	dxgiAdapterObj := NewCOMObject("IDXGIAdapter", 24, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK,
		6: syscall.NewCallback(func(this, iid, outPtr uintptr) uintptr { // GetParent -> IDXGIFactory
			if outPtr != 0 {
				*(*uintptr)(osPtr(outPtr)) = dxgiFactoryObj
			}
			return hresultOK
		}),
		7: syscall.NewCallback(func(this, index, outPtr uintptr) uintptr { // EnumOutputs
			if uint32(index) != 0 {
				return 0x887A0002 // DXGI_ERROR_NOT_FOUND
			}
			if outPtr != 0 {
				*(*uintptr)(osPtr(outPtr)) = dxgiOutputObj
			}
			return hresultOK
		}),
		8: syscall.NewCallback(func(this, outDesc uintptr) uintptr { // GetDesc (DXGI_ADAPTER_DESC)
			if outDesc != 0 {
				b := unsafe.Slice((*byte)(osPtr(outDesc)), 312)
				for i := range b {
					b[i] = 0
				}
				name, _ := syscall.UTF16FromString("ASTRAL Xbox Series GPU")
				dst := unsafe.Slice((*uint16)(osPtr(outDesc)), len(name))
				copy(dst, name)
				// VendorId=AMD (0x1002), DedicatedVideoMemory=10 GiB
				*(*uint32)(osPtr(outDesc + 256)) = 0x1002
				*(*uint64)(osPtr(outDesc + 272)) = uint64(10) << 30
			}
			return hresultOK
		}),
	})
	dxgiDeviceObj := NewCOMObject("IDXGIDevice", 16, map[int]uintptr{
		0: syscall.NewCallback(func(this, iid, outPtr uintptr) uintptr {
			if outPtr != 0 {
				*(*uintptr)(osPtr(outPtr)) = st.deviceObj
			}
			return hresultOK
		}),
		3: cbOK, 4: cbOK, 5: cbOK,
		6: syscall.NewCallback(func(this, iid, outPtr uintptr) uintptr { // GetParent -> IDXGIAdapter
			if outPtr != 0 {
				*(*uintptr)(osPtr(outPtr)) = dxgiAdapterObj
			}
			return hresultOK
		}),
		7: syscall.NewCallback(func(this, outPtr uintptr) uintptr { // GetAdapter
			if outPtr != 0 {
				*(*uintptr)(osPtr(outPtr)) = dxgiAdapterObj
			}
			return hresultOK
		}),
	})

	cbDeviceQI := syscall.NewCallback(func(this, iid, outPtr uintptr) uintptr {
		if outPtr == 0 {
			return hresultInvalidArg
		}
		g := FormatGUID(iid)
		slog.Debug("ID3D12DeviceX!QueryInterface", "iid", g)
		if g == "{54EC77FA-1377-44E6-8C32-88FD5F44C84C}" ||
			g == "{77DB970F-6276-48BA-BA28-070143B4392C}" ||
			g == "{05008617-FBFD-4051-A790-144884B4F6A9}" {
			*(*uintptr)(osPtr(outPtr)) = dxgiDeviceObj
			return hresultOK
		}
		*(*uintptr)(osPtr(outPtr)) = st.deviceObj
		return hresultOK
	})

	signalFence := func(fenceObj uintptr, val uint64) {
		if fenceObj == 0 {
			return
		}
		// La valeur 64-bit du fence vit directement à fenceObj+0x10 (accessible CPU & GPU)
		atomic.StoreUint64((*uint64)(osPtr(fenceObj+0x10)), val)
		st.mu.Lock()
		ws := st.fenceWaiters[fenceObj]
		var remaining []fenceWaiter
		var toWake []uintptr
		for _, w := range ws {
			if val >= w.val {
				toWake = append(toWake, w.event)
			} else {
				remaining = append(remaining, w)
			}
		}
		if len(remaining) == 0 {
			delete(st.fenceWaiters, fenceObj)
		} else {
			st.fenceWaiters[fenceObj] = remaining
		}
		st.mu.Unlock()
		for _, ev := range toWake {
			if ev != 0 {
				_, _, _ = k32SetEvent.Call(ev)
			}
		}
	}

	// Helpers de création d'objets enfants D3D12.X
	cbQueueSignal := syscall.NewCallback(func(this, fenceObj, val uintptr) uintptr {
		signalFence(fenceObj, uint64(val))
		return hresultOK
	})
	cbQueueTimestampFreq := syscall.NewCallback(func(this, outFreq uintptr) uintptr {
		if outFreq == 0 {
			return hresultInvalidArg
		}
		*(*uint64)(osPtr(outFreq)) = 100_000_000 // 100 MHz (Xbox Series GPU clock)
		return hresultOK
	})
	var presents atomic.Uint64
	var lastPresentNs, lastExecNs atomic.Int64
	var inPresent, inExec, inCreatePSO, inSetPSO, inIndirect, inWaitFrame atomic.Bool
	var renderThreadHandle atomic.Uintptr
	var waitFrameCount atomic.Uint64
	k32GetCurrThread := k32.NewProc("GetCurrentThread")
	k32DupHandle := k32.NewProc("DuplicateHandle")
	k32SuspendThread := k32.NewProc("SuspendThread")
	k32ResumeThread := k32.NewProc("ResumeThread")
	k32GetThreadCtx := k32.NewProc("GetThreadContext")
	sampleRenderThread := func() (string, string) {
		h := renderThreadHandle.Load()
		if h == 0 {
			return "no-handle", ""
		}
		prev, _, _ := k32SuspendThread.Call(h)
		if int32(prev) == -1 {
			return "suspend-err", ""
		}
		// CONTEXT x64 (1232 octets alignés sur 16 octets), ContextFlags @ +0x30 = CONTEXT_AMD64|CONTEXT_CONTROL (0x100001)
		var raw [1264]byte
		basePtr := (uintptr(unsafe.Pointer(&raw[0])) + 15) &^ 15
		*(*uint32)(osPtr(basePtr + 0x30)) = 0x00100001
		ok, _, _ := k32GetThreadCtx.Call(h, basePtr)
		var rip, rsp uint64
		var stackSnap [32]uint64
		haveStack := false
		if ok != 0 {
			rsp = *(*uint64)(osPtr(basePtr + 0x98))
			rip = *(*uint64)(osPtr(basePtr + 0xF8))
			if rsp >= 0x10000 && rsp < 0x800000000000 && isGuestReadable(uintptr(rsp), 256) {
				copy(stackSnap[:], unsafe.Slice((*uint64)(osPtr(uintptr(rsp))), 32))
				haveStack = true
			}
		}
		_, _, _ = k32ResumeThread.Call(h)
		if ok == 0 {
			return "ctx-err", ""
		}
		imgBase := uint64(mainImageBase.Load())
		fmtAddr := func(a uint64) string {
			if imgBase != 0 && a >= imgBase && a < imgBase+0x12000000 {
				return fmt.Sprintf("game+0x%X", a-imgBase)
			}
			return fmt.Sprintf("0x%X", a)
		}
		var frames []string
		if haveStack && imgBase != 0 {
			for _, v := range stackSnap {
				if v >= imgBase && v < imgBase+0x12000000 {
					frames = append(frames, fmt.Sprintf("game+0x%X", v-imgBase))
					if len(frames) >= 8 {
						break
					}
				}
			}
		}
		return fmtAddr(rip), strings.Join(frames, ",")
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			lp := lastPresentNs.Load()
			if lp == 0 || presents.Load() < 300 {
				continue
			}
			agoMs := (time.Now().UnixNano() - lp) / 1_000_000
			if agoMs >= 8000 {
				le := lastExecNs.Load()
				var execAgoMs int64 = -1
				if le > 0 {
					execAgoMs = (time.Now().UnixNano() - le) / 1_000_000
				}
				st.mu.Lock()
				fwCount := 0
				for _, ws := range st.fenceWaiters {
					fwCount += len(ws)
				}
				st.mu.Unlock()
				ripStr, stackStr := sampleRenderThread()
				slog.Warn("D3D12X RENDER STALL (>8s sans PresentX)",
					"frame", presents.Load(),
					"presentAgoMs", agoMs,
					"execAgoMs", execAgoMs,
					"inPresent", inPresent.Load(),
					"inExec", inExec.Load(),
					"inCreatePSO", inCreatePSO.Load(),
					"inSetPSO", inSetPSO.Load(),
					"inIndirect", inIndirect.Load(),
					"inWaitFrame", inWaitFrame.Load(),
					"waitFrames", waitFrameCount.Load(),
					"execLists", st.execListsCount.Load(),
					"draws", st.drawCalls.Load(),
					"fenceWaiters", fwCount,
					"renderRIP", ripStr,
					"renderStack", stackStr,
				)
			}
		}
	}()
	cbQueueExecuteLists := syscall.NewCallback(func(this, numLists, listsPtr uintptr) uintptr {
		inExec.Store(true)
		defer inExec.Store(false)
		lastExecNs.Store(time.Now().UnixNano())
		n := uint32(numLists)
		st.execListsCount.Add(uint64(n))
		if n > 0 && n <= 256 && listsPtr >= 0x10000 {
			var execOps []pendingListOp
			st.mu.Lock()
			for i := uint32(0); i < n; i++ {
				cl := *(*uintptr)(osPtr(listsPtr + uintptr(i)*8))
				if cl != 0 {
					if pending := st.listDraws[cl]; len(pending) > 0 {
						if len(st.frameDraws)+len(pending) <= 8192 {
							st.frameDraws = append(st.frameDraws, pending...)
						}
						delete(st.listDraws, cl)
					}
					if ops := st.listOps[cl]; len(ops) > 0 {
						execOps = append(execOps, ops...)
						delete(st.listOps, cl)
					}
				}
			}
			st.mu.Unlock()
			// Exécute les écritures BottomOfPipe et CopyBufferRegion dans l'ordre exact de soumission GPU
			for _, op := range execOps {
				switch op.kind {
				case 0: // Write32
					if op.dst >= 0x10000 && op.dst < 0x800000000000 && isGuestWritable(op.dst, 4) {
						atomic.StoreUint32((*uint32)(osPtr(op.dst)), uint32(op.val))
					}
				case 1: // Write64 / Timestamp
					if op.dst >= 0x10000 && op.dst < 0x800000000000 && isGuestWritable(op.dst, 8) {
						v := op.val
						if op.flags == 1 || op.flags == 2 {
							v = uint64(time.Now().UnixNano() / 100)
						}
						atomic.StoreUint64((*uint64)(osPtr(op.dst)), v)
					}
				case 2: // CopyBufferRegion / CopyResource
					if op.size > 0 && op.size <= (64<<20) && op.dst >= 0x10000 && op.src >= 0x10000 &&
						isGuestReadable(op.src, op.size) && isGuestWritable(op.dst, op.size) {
						copy(unsafe.Slice((*byte)(osPtr(op.dst)), op.size), unsafe.Slice((*byte)(osPtr(op.src)), op.size))
					}
				}
			}
		}
		return hresultOK
	})
	var syncCompileNs atomic.Int64
	cbQueuePresentX := syscall.NewCallback(func(this, numPlanes, planes, params uintptr) uintptr {
		inPresent.Store(true)
		defer inPresent.Store(false)
		if renderThreadHandle.Load() == 0 {
			hProc, _, _ := k32GetCurrProc.Call()
			hThr, _, _ := k32GetCurrThread.Call()
			var dup uintptr
			if ok, _, _ := k32DupHandle.Call(hProc, hThr, hProc, uintptr(unsafe.Pointer(&dup)), 0, 0, 2 /* DUPLICATE_SAME_ACCESS */); ok != 0 && dup != 0 {
				renderThreadHandle.CompareAndSwap(0, dup)
			}
		}
		syncCompileNs.Store(0)
		lastPresentNs.Store(time.Now().UnixNano())
		n := presents.Add(1)
		var resObj uintptr
		var resW, resH, resFmt uint32
		if uint32(numPlanes) > 0 && planes >= 0x10000 {
			resCount := *(*uint32)(osPtr(planes + 8))
			ppRes := *(*uintptr)(osPtr(planes + 0x10))
			if resCount > 0 && ppRes >= 0x10000 {
				resObj = *(*uintptr)(osPtr(ppRes))
			}
		}
		st.mu.Lock()
		clr := st.lastClearColor
		draws := st.frameDraws
		st.frameDraws = nil
		clear(st.frameTexCache)
		dispatches := st.frameDispatches
		st.frameDispatches = nil
		var presentVA uint64
		if resObj != 0 {
			if d, ok := st.resDescs[resObj]; ok {
				resW, resH, resFmt = uint32(d.Width), d.Height, d.Format
			}
			presentVA = st.resGPUAddrs[resObj]
		}
		st.mu.Unlock()
		for i := range draws {
			draws[i].FrameNumber = uint32(n)
			draws[i].PassIndex = uint32(i)
		}
		if n == 1 || n%60 == 0 {
			slog.Info("ID3D12CommandQueueX!PresentX",
				"frame", n,
				"planes", uint32(numPlanes),
				"res", fmt.Sprintf("0x%X", resObj),
				"w", resW, "h", resH, "fmt", resFmt,
				"execLists", st.execListsCount.Load(),
				"draws", st.drawCalls.Load(),
				"dispatches", st.dispatchCalls.Load(),
				"clears", st.clearRTVCalls.Load(),
			)
			if gpuTrace && (n == 60 || n == 840) {
				var summary string
				for s := 8; s < 160; s++ {
					if c := listSlotHits[s].Load(); c > 0 {
						summary += fmt.Sprintf(" #%d=%d", s, c)
					}
				}
				slog.Info("GPU_TRACE CommandListX slots", "frame", n, "slots", summary, "psos", st.psoCreated.Load(), "heaps", st.heapsCreated.Load(), "res", st.resCreated.Load())
			}
		}
		if dumpFrame && ((len(draws) >= 8 && introDumped.CompareAndSwap(false, true)) || (introDumped.Load() && len(draws) == 5 && nextScreenDumped.CompareAndSwap(false, true))) {
			var sb string
			sb += fmt.Sprintf("=== FRAME %d: %d draws, %d dispatches, presentVA=0x%X clear=%v ===\n", n, len(draws), len(dispatches), presentVA, clr)
			for i, d := range draws {
				var texStr string
				if d.SRVTex != nil {
					texStr = fmt.Sprintf("tex=%dx%d fmt=%d swz=0x%X", d.SRVTex.Width, d.SRVTex.Height, d.SRVTex.Format, d.SRVTex.Swizzle)
				}
				sb += fmt.Sprintf("  draw[%d]: idx=%v topo=%d cnt=%d start=%d baseVtx=%d pso=0x%X stride=%d ibFmt=%d vb=%d ib=%d cb=%d tgt=0x%X srv=0x%X %s\n",
					i, d.Indexed, d.Topology, d.VertexCount, d.StartVertex, d.BaseVertex, d.HostPSO, d.VBStride, d.IBFormat, len(d.VBData), len(d.IBData), len(d.CBData), d.TargetVA, d.SRVGuestVA, texStr)
				if len(d.CBData) >= 96 {
					cf := unsafe.Slice((*float32)(unsafe.Pointer(&d.CBData[0])), 24)
					sb += fmt.Sprintf("    CB[0..15]:  (%.4f,%.4f,%.4f,%.4f) (%.4f,%.4f,%.4f,%.4f) (%.5f,%.5f,%.5f,%.5f) (%.5f,%.5f,%.5f,%.5f)\n",
						cf[0], cf[1], cf[2], cf[3], cf[4], cf[5], cf[6], cf[7], cf[8], cf[9], cf[10], cf[11], cf[12], cf[13], cf[14], cf[15])
					sb += fmt.Sprintf("    CB[16..23]: (%.5f,%.5f,%.5f,%.5f) (%.5f,%.5f,%.5f,%.5f)\n",
						cf[16], cf[17], cf[18], cf[19], cf[20], cf[21], cf[22], cf[23])
				}
				if !d.Indexed && d.VBStride >= 12 && d.VBStride%4 == 0 && len(d.VBData) >= int(d.VBStride) {
					nV := int(d.VertexCount)
					if nV > 6 {
						nV = 6
					}
					for v := 0; v < nV; v++ {
						off := (int(d.StartVertex) + v) * int(d.VBStride)
						if off+int(d.VBStride) > len(d.VBData) {
							break
						}
						fl := unsafe.Slice((*float32)(unsafe.Pointer(&d.VBData[off])), d.VBStride/4)
						sb += fmt.Sprintf("    VB[%d]: %v\n", v, fl)
					}
				}
				if d.Indexed && len(d.IBData) > 0 && d.VBStride >= 12 {
					elemSz := 2
					if d.IBFormat == 42 {
						elemSz = 4
					}
					nIdx := int(d.VertexCount)
					if nIdx > 30 {
						nIdx = 30
					}
					var idxs []uint32
					for k := 0; k < nIdx; k++ {
						ioff := (int(d.StartVertex) + k) * elemSz
						if ioff+elemSz > len(d.IBData) {
							break
						}
						if elemSz == 2 {
							idxs = append(idxs, uint32(*(*uint16)(unsafe.Pointer(&d.IBData[ioff]))))
						} else {
							idxs = append(idxs, *(*uint32)(unsafe.Pointer(&d.IBData[ioff])))
						}
					}
					sb += fmt.Sprintf("    IB[%d..]: %v\n", d.StartVertex, idxs)
					seen := map[uint32]bool{}
					for _, vi := range idxs {
						if seen[vi] || len(seen) >= 8 {
							continue
						}
						seen[vi] = true
						vIdx := int(vi) + int(d.BaseVertex)
						off := vIdx * int(d.VBStride)
						if off >= 0 && off+int(d.VBStride) <= len(d.VBData) {
							u0 := *(*uint32)(unsafe.Pointer(&d.VBData[off]))
							fl := unsafe.Slice((*float32)(unsafe.Pointer(&d.VBData[off])), d.VBStride/4)
							sb += fmt.Sprintf("    V[%d]: u0=0x%08X f=%v\n", vIdx, u0, fl)
						}
					}
				}
			}
			_ = os.WriteFile(os.TempDir()+"\\astral_intro_frame.txt", []byte(sb), 0o644)
			slog.Info("ASTRAL_DUMP_FRAME capturée", "frame", n, "draws", len(draws), "dispatches", len(dispatches))
		}
		// Capture diagnostique automatique des trames 3D 1 et 10 (>= 80 draws) pour analyser le pipeline RAGE 9
		// (ExecuteIndirect, DispatchMesh, MRT, Depth, PSOs compilés, slots CommandListX actifs).
		if len(draws) >= 80 {
			f3d := scene3DFrames.Add(1)
			if f3d == 1 || f3d == 10 || f3d == 45 {
				var slotsSummary string
				for s := 8; s < 160; s++ {
					if c := listSlotHits[s].Load(); c > 0 {
						slotsSummary += fmt.Sprintf(" #%d(0x%X)=%d", s, s*8, c)
					}
				}
				withPSO, nonClear := 0, 0
				for _, d := range draws {
					if !d.IsClear {
						nonClear++
						if d.HostPSO != 0 {
							withPSO++
						}
					}
				}
				st.mu.Lock()
				uVS, uPS, uMS, uCS := len(st.uniqueVS), len(st.uniquePS), len(st.uniqueMS), len(st.uniqueCS)
				cGfxUnique, cMeshUnique, cCSUnique := len(st.gfxPSOCache), len(st.meshPSOCache), len(st.csPSOCache)
				st.mu.Unlock()
				var sb strings.Builder
				fmt.Fprintf(&sb, "=== 3D SCENE FRAME %d (3d#%d): %d draws (%d/%d with hostPSO), %d dispatches, presentVA=0x%X ===\n",
					n, f3d, len(draws), withPSO, nonClear, len(dispatches), presentVA)
				fmt.Fprintf(&sb, "PSOs created: gfx=%d mesh=%d cs=%d | Unique shaders: VS=%d PS=%d MS=%d CS=%d\n",
					st.gfxPSOCreated.Load(), st.meshPSOCreated.Load(), st.csPSOCreated.Load(), uVS, uPS, uMS, uCS)
				fmt.Fprintf(&sb, "Compiled unique PSOs: gfx=%d (hits=%d) mesh=%d (hits=%d) cs=%d (hits=%d) dxilDiskHits=%d\n",
					cGfxUnique, st.gfxCacheHits.Load(), cMeshUnique, st.meshCacheHits.Load(), cCSUnique, st.csCacheHits.Load(), shader.DXILCacheHits())
				fmt.Fprintf(&sb, "SLOTS:%s\n", slotsSummary)
				// Dump les 64 premiers draws + les 64 derniers draws (pour toujours voir la chaîne finale post-process/present)
				totalD := len(draws)
				for i, d := range draws {
					if i >= 64 && i < totalD-64 {
						continue
					}
					var texStr string
					if d.SRVTex != nil {
						texStr = fmt.Sprintf("tex=%dx%d/fmt%d", d.SRVTex.Width, d.SRVTex.Height, d.SRVTex.Format)
					}
					fmt.Fprintf(&sb, "  draw[%03d]: clr=%v cs=%v mesh=%v(%dx%dx%d) depth=%v idx=%v topo=%d cnt=%d inst=%d pso=0x%X dxil=%v stride=%d vb=%d ib=%d cb=%d tgt=0x%X srv=0x%X %s\n",
						i, d.IsClear, d.IsCompute, d.IsMesh, d.MeshX, d.MeshY, d.MeshZ, d.IsDepthOnly, d.Indexed, d.Topology, d.VertexCount, d.InstanceCount, d.HostPSO, d.IsDXIL, d.VBStride, len(d.VBData), len(d.IBData), len(d.CBData), d.TargetVA, d.SRVGuestVA, texStr)
				}
				dumpPath := os.TempDir() + "\\astral_3d_frame.txt"
				_ = os.WriteFile(dumpPath, []byte(sb.String()), 0o644)
				slog.Info("ASTRAL_3D_FRAME capturée", "frame", n, "f3d", f3d, "draws", len(draws), "withPSO", withPSO, "nonClear", nonClear,
					"uniqueVS", uVS, "uniquePS", uPS, "uniqueMS", uMS, "uniqueCS", uCS,
					"compiledGfx", cGfxUnique, "compiledMesh", cMeshUnique, "compiledCS", cCSUnique,
					"gfxCacheHits", st.gfxCacheHits.Load(), "dxilDiskHits", shader.DXILCacheHits())
			}
		}
		st.mu.Lock()
		bBase := st.primaryBindlessBase
		bCount := st.primaryBindlessCount
		if bBase == 0 {
			bBase = st.activeBindlessHeapBase
			bCount = st.activeBindlessHeapCount
		}
		st.mu.Unlock()
		// Ne synchroniser le miroir Bindless que si la trame exécute un shader 3D ou Compute DXIL actif
		// (0 overhead sur la vidéo d'intro 4K Bink2, les menus et les artworks).
		hasActiveCompute := false
		hasYUVVideo := false
		for _, dp := range dispatches {
			if dp.HostPSO != 0 {
				hasActiveCompute = true
				break
			}
		}
		for _, d := range draws {
			if d.IsCompute && d.HostPSO != 0 {
				hasActiveCompute = true
			}
			if d.SRVTex != nil && d.ExtraSRVs[0] != nil && d.ExtraSRVs[1] != nil &&
				d.SRVTex.Format == 61 && d.SRVTex.Width >= 1920 {
				hasYUVVideo = true
			}
		}
		// Ne JAMAIS synchroniser Bindless/PageTable pendant la vidéo d'intro 4K Bink2 seule (< 80 draws) :
		// garantit 0 ms de latence sur la vidéo et un audio 100 % fluide, tout en gardant Bindless/PageTable
		// actifs dès que la scène 3D (>= 80 draws) démarre même s'il reste un flux vidéo en transition !
		if os.Getenv("ASTRAL_3D_WORLD") == "1" && (!hasYUVVideo || len(draws) >= 80) && bBase != 0 && bCount > 0 && (hasActiveCompute || len(draws) >= 25) {
			tB := time.Now()
			gpu.SyncHostBindlessHeap(bBase, bCount, isGuestReadable)
			gpu.SyncHostPageTable(isGuestReadable)
			st.profBindlessNs.Add(time.Since(tB).Nanoseconds())
		}
		tP := time.Now()
		gpu.PresentHostFrame(0, clr, presentVA, nil, 0, 0, 0, dispatches, draws...)
		st.profPresentNs.Add(time.Since(tP).Nanoseconds())
		if len(draws) >= 80 {
			slog.Info("ASTRAL_3D_PROF",
				"frame", n, "draws", len(draws),
				"drawMs", st.profDrawNs.Swap(0)/1e6,
				"indirectMs", st.profIndirectNs.Swap(0)/1e6,
				"setRootMs", st.profSetRootNs.Swap(0)/1e6,
				"setPSOMs", st.profSetPSONs.Swap(0)/1e6,
				"execMs", st.profExecNs.Swap(0)/1e6,
				"copyMs", st.profCopyNs.Swap(0)/1e6,
				"waitFrameMs", st.profWaitFrameNs.Swap(0)/1e6,
				"bindlessMs", st.profBindlessNs.Swap(0)/1e6,
				"presentMs", st.profPresentNs.Swap(0)/1e6,
			)
		}
		return hresultOK
	})
	// Vtables partagées O(1) pour Queue, Allocator, DescriptorHeap, Resource, PSO et enfants génériques
	// (évite la limite de 2000 syscall.NewCallback du runtime Go lorsque le jeu crée des milliers de ressources).
	var pageMapLogged atomic.Bool
	cbQueueCopyPageMappings := syscall.NewCallback(func(this, countArg, batchesPtr, poolArg, poolPagesArg, flagsArg uintptr) uintptr {
		count := uint32(countArg)
		pool := uint64(poolArg)
		poolPages := uint32(poolPagesArg)
		if count == 0 || batchesPtr < 0x10000 {
			return hresultOK
		}
		type pageRange struct {
			kind  uint32
			start uint32
			count uint32
		}
		type pageBatch struct {
			destination uint64
			count       uint32
			_pad        uint32
			ranges      uintptr
		}
		const pageBytes = uint64(64 << 10)
		batches := unsafe.Slice((*pageBatch)(osPtr(batchesPtr)), count)
		var mappedPages uint64
		for _, b := range batches {
			if b.ranges < 0x10000 || b.count == 0 {
				continue
			}
			ranges := unsafe.Slice((*pageRange)(osPtr(b.ranges)), b.count)
			at := b.destination
			for _, r := range ranges {
				lenBytes := uint64(r.count) * pageBytes
				src := pool + uint64(r.start)*pageBytes
				switch r.kind {
				case 0: // plage contiguë depuis le pool
					if uint64(r.start)+uint64(r.count) <= uint64(poolPages) {
						if xmemMapAlias(at, src, lenBytes) {
							mappedPages += uint64(r.count)
						}
					}
				case 1: // page constante répétée r.count fois
					if r.start < poolPages {
						for k := uint64(0); k < uint64(r.count); k++ {
							if xmemMapAlias(at+k*pageBytes, src, pageBytes) {
								mappedPages++
							}
						}
					}
				case 2: // démapping
					_ = xmemMapAlias(at, 0, lenBytes)
				case 3: // inchangé
				}
				at += lenBytes
			}
		}
		if mappedPages > 0 && pageMapLogged.CompareAndSwap(false, true) {
			slog.Info("ID3D12CommandQueueX!CopyPageMappingsBatchX actif", "batches", count, "mappedPages", mappedPages, "pool", fmt.Sprintf("0x%X", pool))
		}
		return hresultOK
	})
	queueProto := NewCOMObjectWithHeader("ID3D12CommandQueueX", 48, 0x40, map[int]uintptr{
		3:  cbOK, // GetPrivateData
		4:  cbOK, // SetPrivateData
		5:  cbOK, // SetPrivateDataInterface
		6:  cbOK, // SetName
		7:  cbGetDevice,
		10: cbQueueExecuteLists,     // ExecuteCommandLists
		14: cbQueueSignal,           // Signal (2020)
		15: cbOK,                    // Wait (2020)
		16: cbQueueSignal,           // Signal (2026, 0x80)
		17: cbOK,                    // Wait (2026, 0x88)
		18: cbQueueTimestampFreq,    // GetTimestampFrequency (2026, 0x90)
		23: cbOK,                    // SuspendX (0xB8)
		24: cbOK,                    // ResumeX (0xC0)
		29: cbQueueCopyPageMappings, // CopyPageMappingsBatchX (2020)
		30: cbQueuePresentX,         // PresentX (2020, 0xF0)
		31: cbQueueCopyPageMappings, // CopyPageMappingsBatchX (2026, 0xF8)
		32: cbQueuePresentX,         // PresentX (2026, 0x100)
		33: cbQueueExecuteLists,     // ExecuteCommandListsX (2020)
		34: cbQueueSignal,           // Signal2X (2026, 0x110)
		35: cbQueueExecuteLists,     // ExecuteCommandListsX (2026, 0x118)
	})
	queueVtable := *(*uintptr)(osPtr(queueProto))
	newQueue := func() uintptr {
		st.queuesCreated.Add(1)
		mem, _, _ := k32VirtualAlloc.Call(0, 0x40, 0x3000, 0x04)
		if mem != 0 {
			*(*uintptr)(osPtr(mem)) = queueVtable
		}
		return mem
	}

	allocProto := NewCOMObject("ID3D12CommandAllocatorX", 16, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK, 7: cbGetDevice,
		8: cbOK, // Reset
		9: cbOK, // ResetX / Free
	})
	allocVtable := *(*uintptr)(osPtr(allocProto))
	newAllocator := func() uintptr {
		mem, _, _ := k32VirtualAlloc.Call(0, 0x20, 0x3000, 0x04)
		if mem != 0 {
			*(*uintptr)(osPtr(mem)) = allocVtable
		}
		return mem
	}

	// Vtable partagée pour toutes les ID3D12GraphicsCommandListX (GTA VI en crée 581+ au boot).
	// En-tête de 0x1000 octets mis à zéro : PutPointer==LimitPointer==0 ET protège jusqu'au-delà de +0x564.
	cbListCopyMem := syscall.NewCallback(func(this, dst, src, length, flags uintptr) uintptr {
		if dst >= 0x10000 && src >= 0x10000 && length > 0 && length <= (256<<20) {
			copy(unsafe.Slice((*byte)(osPtr(dst)), length), unsafe.Slice((*byte)(osPtr(src)), length))
		}
		return 0
	})
	var copyTexHits atomic.Uint64
	cbListCopyTexRegion := syscall.NewCallback(func(this, pDst, dstX, dstY, dstZ, pSrc, pSrcBox uintptr) uintptr {
		listSlotHits[16].Add(1)
		n := copyTexHits.Add(1)
		if pDst < 0x10000 || pSrc < 0x10000 {
			return 0
		}
		dstRes := *(*uintptr)(osPtr(pDst))
		dstType := *(*uint32)(osPtr(pDst + 8))
		srcRes := *(*uintptr)(osPtr(pSrc))
		srcType := *(*uint32)(osPtr(pSrc + 8))
		st.mu.Lock()
		dstVA := st.resGPUAddrs[dstRes]
		dstDesc := st.resDescs[dstRes]
		srcVA := st.resGPUAddrs[srcRes]
		srcDesc := st.resDescs[srcRes]
		st.mu.Unlock()
		if n <= 8 {
			slog.Info("ID3D12GraphicsCommandListX!CopyTextureRegion",
				"n", n, "dstType", dstType, "srcType", srcType,
				"dstVA", fmt.Sprintf("0x%X", dstVA), "dstW", dstDesc.Width, "dstH", dstDesc.Height, "dstFmt", dstDesc.Format,
				"dstX", uint32(dstX), "dstY", uint32(dstY),
				"srcVA", fmt.Sprintf("0x%X", srcVA))
		}
		if dstVA < 0x10000 || srcVA < 0x10000 {
			return 0
		}
		// Copie PLACED_FOOTPRINT (Type=1) -> SUBRESOURCE_INDEX (Type=0) pour textures linéaires (ex: atlas glyphes Scaleform)
		if dstType == 0 && srcType == 1 && dstDesc.Width > 0 && dstDesc.Height > 0 {
			srcOff := *(*uint64)(osPtr(pSrc + 16))
			fpFmt := *(*uint32)(osPtr(pSrc + 24))
			fpW := *(*uint32)(osPtr(pSrc + 28))
			fpH := *(*uint32)(osPtr(pSrc + 32))
			fpPitch := *(*uint32)(osPtr(pSrc + 40))
			if fpFmt == 0 {
				fpFmt = dstDesc.Format
			}
			bpe, block, _ := gpu.DXGIFormatMetrics(fpFmt)
			if block == 1 && bpe > 0 && fpW > 0 && fpH > 0 && fpPitch > 0 {
				srcX0, srcY0 := uint32(0), uint32(0)
				cpW, cpH := fpW, fpH
				if pSrcBox >= 0x10000 {
					left := *(*uint32)(osPtr(pSrcBox + 0))
					top := *(*uint32)(osPtr(pSrcBox + 4))
					right := *(*uint32)(osPtr(pSrcBox + 12))
					bottom := *(*uint32)(osPtr(pSrcBox + 16))
					if right > left && bottom > top {
						srcX0, srcY0 = left, top
						cpW, cpH = right-left, bottom-top
					}
				}
				dstPitch := uint32(dstDesc.Width) * bpe
				rowBytes := cpW * bpe
				for row := uint32(0); row < cpH; row++ {
					dy := uint32(dstY) + row
					if dy >= dstDesc.Height {
						break
					}
					sAddr := uintptr(srcVA+srcOff) + uintptr(srcY0+row)*uintptr(fpPitch) + uintptr(srcX0*bpe)
					dAddr := uintptr(dstVA) + uintptr(dy)*uintptr(dstPitch) + uintptr(uint32(dstX)*bpe)
					if isGuestReadable(sAddr, uint64(rowBytes)) && isGuestReadable(dAddr, uint64(rowBytes)) {
						copy(unsafe.Slice((*byte)(osPtr(dAddr)), rowBytes), unsafe.Slice((*byte)(osPtr(sAddr)), rowBytes))
					}
				}
			}
		}
		_ = srcDesc
		return 0
	})
	cbListAllocUpload := syscall.NewCallback(func(this, size, align uintptr) uintptr {
		if size == 0 || size > (256<<20) {
			return 0
		}
		a := align
		if a < 16 {
			a = 16
		}
		// Allocation alignée dans la mémoire virtuelle OS (64 KiB aligné par VirtualAlloc)
		allocSize := (size + a + 4095) &^ 4095
		mem, _, _ := k32VirtualAlloc.Call(0, allocSize, 0x3000, 0x04)
		return mem
	})
	// Enregistre les slots réellement appelés sur ID3D12GraphicsCommandListX (une fois par slot)
	var listSlotLogged [160]atomic.Bool
	cmdListSlots := map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK, 7: cbGetDevice,
	}
	for s := 8; s < 160; s++ {
		slotIdx := s
		cmdListSlots[s] = syscall.NewCallback(func() uintptr {
			listSlotHits[slotIdx].Add(1)
			if listSlotLogged[slotIdx].CompareAndSwap(false, true) {
				slog.Debug("ID3D12GraphicsCommandListX slot appelé", "slot", slotIdx, "offset", fmt.Sprintf("0x%X", slotIdx*8))
			}
			return hresultOK
		})
	}
	var hdrDumpOnce, tonemapDumpOnce atomic.Bool
	recordDrawPass := func(cmdList uintptr, indexed bool, count, instCount, startLoc uint32, baseVtx int32, startInst uint32) {
		t0 := time.Now()
		defer func() { st.profDrawNs.Add(time.Since(t0).Nanoseconds()) }()
		st.mu.Lock()
		ls := st.getListStateLocked(cmdList)
		if ls.hostPSO == 0 && ls.gfxGuestPSO != nil {
			gp := ls.gfxGuestPSO
			if gp.hostPSO == 0 && gp.hasVS {
				if cached, ok := st.gfxPSOCache[makeGfxPSOKey(gp)]; ok && cached.hostPSO != 0 {
					gp.hostPSO = cached.hostPSO
					gp.isDXIL = cached.isDXIL
					gp.vsCBSlot = cached.vsCBSlot
					gp.psCBSlot = cached.psCBSlot
					gp.psSRVSlots = cached.psSRVSlots
					gp.psSRVCount = cached.psSRVCount
				}
			}
			if gp.hostPSO != 0 {
				ls.hostPSO = gp.hostPSO
				ls.isDXIL = gp.isDXIL
				ls.cbSlot = gp.vsCBSlot
				ls.psCBSlot = gp.psCBSlot
				ls.psSRVSlots = gp.psSRVSlots
				ls.psSRVCount = gp.psSRVCount
			}
		}
		if len(st.listDraws[cmdList]) < 2048 {
			psoWhy := "ok"
			if ls.hostPSO == 0 {
				if ls.gfxGuestPSO == nil {
					psoWhy = "nilGP"
				} else if ls.gfxGuestPSO.failReason != "" {
					psoWhy = ls.gfxGuestPSO.failReason
				} else if !ls.gfxGuestPSO.hasVS {
					psoWhy = "noVS"
				} else if !ls.gfxGuestPSO.hasPS {
					psoWhy = "noPS"
				} else if !ls.gfxGuestPSO.compiled.Load() {
					psoWhy = "uncomp"
				} else {
					psoWhy = "inQueue"
				}
			}
			_ = psoWhy
			pass := gpu.HostDrawPass{
				HasDSV:         ls.hasDSV,
				DSVGuestVA:     ls.dsvVA,
				IsDepthOnly:    ls.rtvCount == 0 && ls.rtvVA == 0 && ls.gfxGuestPSO != nil && !ls.gfxGuestPSO.hasPS,
				Indexed:        indexed,
				Topology:       ls.topology,
				VertexCount:    count,
				InstanceCount:  instCount,
				StartVertex:    startLoc,
				BaseVertex:     baseVtx,
				StartInstance:  startInst,
				HostPSO:        ls.hostPSO,
				IsDXIL:         ls.isDXIL,
				TargetVA:       ls.rtvVA,
				TargetW:        ls.rtvW,
				TargetH:        ls.rtvH,
				ExtraTargetVAs: ls.extraRTVVAs,
				NumTargets:     ls.rtvCount,
				SRVGuestVA:     ls.srvVA,
				VBStride:       ls.vbStride,
				IBFormat:       ls.ibFormat,
				UserData:       ls.gfxUserData,
			}
			if os.Getenv("ASTRAL_3D_SCREENSHOT") == "1" && count == 3 && ls.gfxGuestPSO != nil && ls.gfxGuestPSO.hasPS {
				if ls.rtvVA == 0x1020000000 && hdrDumpOnce.CompareAndSwap(false, true) {
					_ = os.WriteFile(os.TempDir()+"\\astral_hdr_vs.dxbc", st.dxbcBlobs[ls.gfxGuestPSO.vsHash], 0o644)
					_ = os.WriteFile(os.TempDir()+"\\astral_hdr_ps.dxbc", st.dxbcBlobs[ls.gfxGuestPSO.psHash], 0o644)
					slog.Info("ASTRAL_HDR_DUMP", "tgt", fmt.Sprintf("0x%X", ls.rtvVA), "srv", fmt.Sprintf("0x%X", ls.srvVA),
						"ud", fmt.Sprintf("%08X %08X %08X %08X %08X %08X %08X %08X",
							ls.gfxUserData[0], ls.gfxUserData[1], ls.gfxUserData[2], ls.gfxUserData[3],
							ls.gfxUserData[4], ls.gfxUserData[5], ls.gfxUserData[6], ls.gfxUserData[7]))
				}
				if ls.srvVA == 0x1020000000 && ls.rtvVA != 0x10261C0000 && tonemapDumpOnce.CompareAndSwap(false, true) {
					_ = os.WriteFile(os.TempDir()+"\\astral_tonemap_vs.dxbc", st.dxbcBlobs[ls.gfxGuestPSO.vsHash], 0o644)
					_ = os.WriteFile(os.TempDir()+"\\astral_tonemap_ps.dxbc", st.dxbcBlobs[ls.gfxGuestPSO.psHash], 0o644)
					slog.Info("ASTRAL_TONEMAP_DUMP", "tgt", fmt.Sprintf("0x%X", ls.rtvVA), "srv", fmt.Sprintf("0x%X", ls.srvVA),
						"ud", fmt.Sprintf("%08X %08X %08X %08X %08X %08X %08X %08X",
							ls.gfxUserData[0], ls.gfxUserData[1], ls.gfxUserData[2], ls.gfxUserData[3],
							ls.gfxUserData[4], ls.gfxUserData[5], ls.gfxUserData[6], ls.gfxUserData[7]))
				}
			}
			var ibElemSize uint32 = 2
			if ls.ibFormat == 42 { // DXGI_FORMAT_R32_UINT
				ibElemSize = 4
			}
			var maxVtxIdx uint64
			hasMaxVtx := false
			if indexed && ls.ibVA >= 0x10000 && ls.ibSize > 0 {
				cpLen := ls.ibSize
				if count > 0 {
					needIB := (uint64(startLoc) + uint64(count)) * uint64(ibElemSize)
					if needIB > 0 && needIB < uint64(cpLen) {
						cpLen = uint32(needIB)
					}
				}
				if cpLen > (1 << 20) {
					cpLen = 1 << 20
				}
				pass.IBData = make([]byte, cpLen)
				copy(pass.IBData, unsafe.Slice((*byte)(osPtr(ls.ibVA)), cpLen))
				// Calcule l'indice de sommet maximal réellement référencé pour ne copier que la tranche utile du VB
				// (évite de copier 800 KiB de ring-buffer par draw et de déborder UploadVB 32 MiB -> triangles qui scintillent).
				startByte := uint64(startLoc) * uint64(ibElemSize)
				endByte := startByte + uint64(count)*uint64(ibElemSize)
				if count > 0 && endByte <= uint64(len(pass.IBData)) {
					if ibElemSize == 2 {
						for o := startByte; o+2 <= endByte; o += 2 {
							idx := uint64(pass.IBData[o]) | (uint64(pass.IBData[o+1]) << 8)
							if idx > maxVtxIdx {
								maxVtxIdx = idx
							}
						}
					} else {
						for o := startByte; o+4 <= endByte; o += 4 {
							idx := uint64(pass.IBData[o]) | (uint64(pass.IBData[o+1]) << 8) | (uint64(pass.IBData[o+2]) << 16) | (uint64(pass.IBData[o+3]) << 24)
							if idx > maxVtxIdx {
								maxVtxIdx = idx
							}
						}
					}
					hasMaxVtx = true
				}
			}
			if ls.vbVA >= 0x10000 && ls.vbSize > 0 {
				cpLen := ls.vbSize
				if ls.vbStride > 0 {
					if !indexed && count > 0 {
						needVB := (uint64(startLoc) + uint64(count)) * uint64(ls.vbStride)
						if needVB > 0 && needVB < uint64(cpLen) {
							cpLen = uint32(needVB)
						}
					} else if indexed && hasMaxVtx {
						topVtx := int64(baseVtx) + int64(maxVtxIdx) + 1
						if topVtx > 0 {
							needVB := uint64(topVtx) * uint64(ls.vbStride)
							if needVB > 0 && needVB < uint64(cpLen) {
								cpLen = uint32(needVB)
							}
						}
					}
				}
				if cpLen > (1 << 20) {
					cpLen = 1 << 20
				}
				pass.VBData = make([]byte, cpLen)
				copy(pass.VBData, unsafe.Slice((*byte)(osPtr(ls.vbVA)), cpLen))
			}
			for evbIdx := 0; evbIdx < 3; evbIdx++ {
				ev := ls.extraVBs[evbIdx]
				if ev.va >= 0x10000 && ev.size > 0 && ev.stride > 0 {
					ecp := ev.size
					if ecp > (256 << 10) {
						ecp = 256 << 10
					}
					if isGuestReadable(ev.va, uint64(ecp)) {
						eb := make([]byte, ecp)
						copy(eb, unsafe.Slice((*byte)(osPtr(ev.va)), ecp))
						pass.ExtraVBs[evbIdx] = gpu.HostVBSlice{Data: eb, Stride: ev.stride}
					}
				}
			}
			readCB := func(slot uint32) []byte {
				cbVA := ls.rootVA
				cbSz := ls.rootSize
				if slot < 16 && ls.cbvSlots[slot].va >= 0x10000 {
					cbVA = ls.cbvSlots[slot].va
					cbSz = ls.cbvSlots[slot].size
				}
				if cbVA < 0x10000 {
					return nil
				}
				cbLen := cbSz
				if cbLen < 1024 {
					cbLen = 1024
				}
				if cbLen > 16384 {
					cbLen = 16384
				}
				avail := guestReadableLen(cbVA, uint64(cbLen))
				if avail == 0 {
					return nil
				}
				buf := make([]byte, avail)
				copy(buf, unsafe.Slice((*byte)(osPtr(cbVA)), avail))
				return buf
			}
			pass.CBData = readCB(ls.cbSlot)
			if ls.psCBSlot != ls.cbSlot {
				pass.PSCBData = readCB(ls.psCBSlot)
			}
			cloneSRV := func(src *gpu.HostTextureUpload) *gpu.HostTextureUpload {
				if src == nil || st.rtvSeenVAs[src.GuestVA] {
					return nil
				}
				if cached, ok := st.frameTexCache[src.GuestVA]; ok {
					return cached
				}
				tx := *src
				if tx.GuestVA >= 0x10000 && tx.Width > 0 && tx.Height > 0 && tx.Width <= 4096 && tx.Height <= 4096 {
					bpe, block, _ := gpu.DXGIFormatMetrics(tx.Format)
					sz := gpu.TiledSizeBytes(tx.Width, tx.Height, bpe, block, tx.Swizzle)
					mip0Off := gpu.Mip0OffsetRDNA2(tx.Width, tx.Height, tx.MipLevels, bpe, block, tx.Swizzle)
					srcAddr := uintptr(tx.GuestVA + mip0Off)
					if mip0Off > 0 && !isGuestReadable(srcAddr, sz) {
						srcAddr = uintptr(tx.GuestVA)
					}
					if sz > 0 && sz <= (16<<20) && isGuestReadable(srcAddr, sz) {
						var pix []byte
						// Réutilise un tampon préalloué par VA pour les plans vidéo 4K YUV (R8_UNORM >= 1920px) :
						// élimine ~740 Mio/s d'allocations heap et les pauses GC pendant la vidéo d'intro.
						if tx.Format == 61 && tx.Width >= 1920 && len(st.yuvPlanePool) < 16 {
							buf := st.yuvPlanePool[src.GuestVA]
							if uint64(len(buf)) != sz {
								buf = make([]byte, sz)
								st.yuvPlanePool[src.GuestVA] = buf
							}
							pix = buf
						} else {
							pix = make([]byte, sz)
						}
						copy(pix, unsafe.Slice((*byte)(osPtr(srcAddr)), sz))
						tx.Pixels = pix
						st.frameTexCache[src.GuestVA] = &tx
						return &tx
					}
				}
				return nil
			}
			if ls.psSRVCount > 0 {
				for si := 0; si < ls.psSRVCount && si < 4; si++ {
					gSlot := ls.psSRVSlots[si]
					var src *gpu.HostTextureUpload
					if gSlot < 16 {
						src = ls.srvSlots[gSlot]
					}
					if si == 0 {
						if src == nil {
							src = ls.srvTex
						}
						if src != nil {
							pass.SRVGuestVA = src.GuestVA
							pass.SRVTex = cloneSRV(src)
						}
					} else if src != nil {
						pass.ExtraSRVGuestVAs[si-1] = src.GuestVA
						pass.ExtraSRVs[si-1] = cloneSRV(src)
					}
				}
			} else if ls.srvTex != nil {
				pass.SRVTex = cloneSRV(ls.srvTex)
			}
			st.listDraws[cmdList] = append(st.listDraws[cmdList], pass)
		}
		st.mu.Unlock()
	}
	var bindPSOOnList func(cmdList, pso uintptr)
	cbListReset := syscall.NewCallback(func(this, alloc, initPSO uintptr) uintptr {
		listSlotHits[10].Add(1)
		st.mu.Lock()
		delete(st.listDraws, this)
		delete(st.listOps, this)
		st.listStates[this] = &cmdListState{}
		st.mu.Unlock()
		if initPSO != 0 && bindPSOOnList != nil {
			bindPSOOnList(this, initPSO)
		}
		return hresultOK
	})
	cbListResetX := syscall.NewCallback(func(this, alloc, initPSO uintptr) uintptr {
		listSlotHits[139].Add(1)
		st.mu.Lock()
		delete(st.listDraws, this)
		delete(st.listOps, this)
		st.listStates[this] = &cmdListState{}
		st.mu.Unlock()
		if initPSO != 0 && bindPSOOnList != nil {
			bindPSOOnList(this, initPSO)
		}
		return hresultOK
	})
	cbListDrawInst := syscall.NewCallback(func(this, vtxCount, instCount, startVtx, startInst uintptr) uintptr {
		listSlotHits[12].Add(1)
		n := st.drawCalls.Add(1)
		recordDrawPass(this, false, uint32(vtxCount), uint32(instCount), uint32(startVtx), 0, uint32(startInst))
		if gpuTrace && n <= 12 {
			slog.Info("GPU_TRACE DrawInstanced", "n", n, "vtx", uint32(vtxCount), "inst", uint32(instCount), "startVtx", uint32(startVtx), "startInst", uint32(startInst))
		}
		return 0
	})
	cbListDrawIdx := syscall.NewCallback(func(this, idxCount, instCount, startIdx, baseVtx, startInst uintptr) uintptr {
		listSlotHits[13].Add(1)
		n := st.drawCalls.Add(1)
		recordDrawPass(this, true, uint32(idxCount), uint32(instCount), uint32(startIdx), int32(baseVtx), uint32(startInst))
		if gpuTrace && n <= 12 {
			slog.Info("GPU_TRACE DrawIndexedInstanced", "n", n, "idx", uint32(idxCount), "inst", uint32(instCount), "startIdx", uint32(startIdx), "baseVtx", int32(baseVtx))
		}
		return 0
	})
	cbListDrawIdxX := syscall.NewCallback(func(this, idxCount, instCount, startIdx, baseVtx, startInst uintptr) uintptr {
		listSlotHits[81].Add(1)
		n := st.drawCalls.Add(1)
		recordDrawPass(this, true, uint32(idxCount), uint32(instCount), uint32(startIdx), int32(baseVtx), uint32(startInst))
		if gpuTrace && n <= 12 {
			slog.Info("GPU_TRACE DrawIndexedX", "n", n, "idx", uint32(idxCount), "inst", uint32(instCount), "startIdx", uint32(startIdx))
		}
		return 0
	})
	uiOnlyFast := os.Getenv("ASTRAL_3D_WORLD") != "1"
	cbListDispatch := syscall.NewCallback(func(this, x, y, z uintptr) uintptr {
		if uiOnlyFast {
			return 0
		}
		listSlotHits[14].Add(1)
		st.dispatchCalls.Add(1)
		st.mu.Lock()
		ls := st.getListStateLocked(this)
		if ls.hostCSPSO != 0 && len(st.listDraws[this]) < 4096 {
			dp := gpu.HostDrawPass{
				IsCompute: true,
				MeshX:     uint32(x),
				MeshY:     uint32(y),
				MeshZ:     uint32(z),
				HostPSO:   ls.hostCSPSO,
				UserData:  ls.csUserData,
			}
			csVA := ls.csRootVA
			csSz := ls.csRootSize
			if csVA < 0x10000 {
				csVA = ls.rootVA
				csSz = ls.rootSize
			}
			if csVA >= 0x10000 {
				if csSz < 256 {
					csSz = 256
				}
				if csSz > 4096 {
					csSz = 4096
				}
				if isGuestReadable(csVA, uint64(csSz)) {
					dp.CBData = make([]byte, csSz)
					copy(dp.CBData, unsafe.Slice((*byte)(osPtr(csVA)), csSz))
				}
			}
			st.listDraws[this] = append(st.listDraws[this], dp)
		}
		st.mu.Unlock()
		return 0
	})
	cbListClearRTV := syscall.NewCallback(func(this, rtvHandle, colorPtr, numRects, rects uintptr) uintptr {
		listSlotHits[52].Add(1)
		n := st.clearRTVCalls.Add(1)
		if colorPtr >= 0x10000 {
			c := *(*[4]float32)(osPtr(colorPtr))
			st.mu.Lock()
			st.lastClearColor = c
			st.hasClearColor = true
			var rtvVA uint64
			var rtvW, rtvH uint32
			var res uintptr
			if r := st.rtvResources[rtvHandle]; r != 0 {
				res = r
			} else if rtvHandle >= 0x10000 && rtvHandle < 0x800000000000 && *(*uint32)(osPtr(rtvHandle)) == 0x52545631 {
				res = *(*uintptr)(osPtr(rtvHandle + 8))
			}
			if res != 0 {
				rtvVA = st.resGPUAddrs[res]
				if d, ok := st.resDescs[res]; ok {
					rtvW, rtvH = uint32(d.Width), d.Height
				}
			}
			if rtvVA != 0 && len(st.listDraws[this]) < 2048 {
				st.listDraws[this] = append(st.listDraws[this], gpu.HostDrawPass{
					IsClear:    true,
					TargetVA:   rtvVA,
					TargetW:    rtvW,
					TargetH:    rtvH,
					ClearColor: c,
				})
			}
			st.mu.Unlock()
			if gpuTrace && n <= 8 {
				slog.Info("GPU_TRACE ClearRenderTargetView", "n", n, "rtv", fmt.Sprintf("0x%X", rtvHandle), "va", fmt.Sprintf("0x%X", rtvVA), "rgba", c)
			}
		}
		return 0
	})
	describeDXBCBytes := func(data []byte) string {
		if len(data) < 32 {
			return "none"
		}
		c, err := shader.ParseDXBC(data)
		if err != nil {
			return fmt.Sprintf("len=%d err=%v", len(data), err)
		}
		var parts string
		for _, pt := range c.Parts {
			parts += pt.FourCC.String() + ","
		}
		progs, perr := shader.ExtractNativePrograms(c)
		if perr != nil || len(progs) == 0 {
			return fmt.Sprintf("len=%d parts=[%s] nativeErr=%v", len(data), parts, perr)
		}
		var nat string
		for _, pr := range progs {
			insts := shader.DecodeGFX10(pr.Code)
			nat += fmt.Sprintf("%s(%dB/%dins/w64=%v/v%d/s%d/res=%d) ", pr.Stage, len(pr.Code), len(insts), pr.Wave64, pr.VGPRs, pr.SGPRs, len(pr.UsedResources))
		}
		return fmt.Sprintf("len=%d parts=[%s] native=[%s]", len(data), parts, nat)
	}
	// Pools de compilation strictement séparés :
	// - gfxCompileSem (3 workers) + budget synchrone 350 ms/trame EXCLUSIF aux PSO Graphics (VS+PS),
	//   afin que les ~50 PSO 3D & post-process de la scène compilent dès les premières trames.
	// - csCompileSem (1 seul worker arrière-plan, priorité basse) qui cède le passage tant qu'un PSO Graphics
	//   est en attente et évite de saturer tous les cœurs (zéro coupure audio XAPU, zéro stall 10-20 s).
	gfxWorkers := runtime.GOMAXPROCS(0) / 2
	if gfxWorkers > 3 {
		gfxWorkers = 3
	}
	if gfxWorkers < 2 {
		gfxWorkers = 2
	}
	gfxCompileSem := make(chan struct{}, gfxWorkers)
	meshCompileSem := make(chan struct{}, 2)
	csCompileSem := make(chan struct{}, 1)
	var pendingGfx atomic.Int32
	var gfxDXILWarns atomic.Int32
	compileGuestPSO := func(psoObj uintptr, gp *guestPSO) {
		if gp.hasCS && !gp.hasVS {
			// Cache mémoire immédiat par hash CS : évite de recompiler les variantes Compute identiques.
			st.mu.Lock()
			if cachedCS, ok := st.csPSOCache[gp.csHash]; ok && cachedCS != 0 {
				gp.hostPSO = cachedCS
				gp.isDXIL = true
				st.mu.Unlock()
				st.csCacheHits.Add(1)
				return
			}
			if _, busy := st.csInFlight[gp.csHash]; busy {
				st.mu.Unlock()
				gp.compiled.Store(false)
				return
			}
			csData := st.dxbcBlobs[gp.csHash]
			if len(csData) < 32 {
				st.mu.Unlock()
				return
			}
			// Évite d'engorger le compilateur D3D12 et le GC Go avec des méga-compute shaders (> 16 Ko RDNA2 ≈ > 4000 ins -> 1 Mo DXIL)
			// pendant l'entrée et les 120 premières trames de la scène 3D (cause des stalls de 7s et saccades audio !).
			if len(csData) > 16*1024 && scene3DFrames.Load() < 120 {
				st.mu.Unlock()
				gp.compiled.Store(false)
				return
			}
			st.csInFlight[gp.csHash] = struct{}{}
			st.mu.Unlock()
			go func() {
				defer func() {
					st.mu.Lock()
					delete(st.csInFlight, gp.csHash)
					st.mu.Unlock()
				}()
				if uiOnlyFast {
					return
				}
				csCompileSem <- struct{}{}
				defer func() {
					time.Sleep(4 * time.Millisecond) // laisse respirer le thread audio Opus & le rendu
					<-csCompileSem
				}()
				for pendingGfx.Load() > 0 {
					time.Sleep(2 * time.Millisecond)
				}
				st.mu.Lock()
				if cachedCS, ok := st.csPSOCache[gp.csHash]; ok && cachedCS != 0 {
					gp.hostPSO = cachedCS
					gp.isDXIL = true
					st.mu.Unlock()
					st.csCacheHits.Add(1)
					return
				}
				st.mu.Unlock()
				csC, err := shader.ParseDXBC(csData)
				if err != nil {
					return
				}
				csProgs, err := shader.ExtractNativePrograms(csC)
				if err != nil || len(csProgs) == 0 {
					return
				}
				csDX, err := shader.EmitDXILCached(csData, csC, csProgs[0])
				if err != nil || csDX == nil || len(csDX.Bytecode) == 0 {
					return
				}
				hPSO, cerr := gpu.CreateHostComputePSOFromDXIL(csDX.Bytecode)
				if cerr != nil || hPSO == 0 {
					slog.Warn("Compute DXIL SM 6.6 rejeté",
						"guestPSO", fmt.Sprintf("0x%X", psoObj),
						"cs", fmt.Sprintf("%d/%d ins (%dB)", csDX.LoweredInsts, csDX.TotalInsts, len(csDX.Bytecode)),
						"err", cerr)
					return
				}
				st.mu.Lock()
				gp.hostPSO = hPSO
				gp.isDXIL = true
				st.csPSOCache[gp.csHash] = hPSO
				st.mu.Unlock()
				st.compiledCS.Add(1)
				gpu.ReportWorldShaderCompiled()
				slog.Info("Compute PSO RDNA2->DXIL SM 6.6 pur Go compilé",
					"guestPSO", fmt.Sprintf("0x%X", psoObj),
					"hostPSO", fmt.Sprintf("0x%X", hPSO),
					"cs", fmt.Sprintf("%d/%d ins (%dB)", csDX.LoweredInsts, csDX.TotalInsts, len(csDX.Bytecode)),
					"missing", csDX.MissingOps)
			}()
			return
		}
		if gp.hasMS {
			var meshKey [32]byte
			copy(meshKey[0:16], gp.msHash[:])
			if gp.hasPS {
				copy(meshKey[16:32], gp.psHash[:])
			}
			st.mu.Lock()
			if cachedM, ok := st.meshPSOCache[meshKey]; ok && cachedM.hostPSO != 0 {
				gp.hostPSO = cachedM.hostPSO
				gp.isDXIL = true
				gp.vsCBSlot = cachedM.vsCBSlot
				gp.psCBSlot = cachedM.psCBSlot
				gp.psSRVSlots = cachedM.psSRVSlots
				gp.psSRVCount = cachedM.psSRVCount
				st.mu.Unlock()
				st.meshCacheHits.Add(1)
				return
			}
			if _, busy := st.meshInFlight[meshKey]; busy {
				st.mu.Unlock()
				gp.compiled.Store(false)
				return
			}
			msData := st.dxbcBlobs[gp.msHash]
			var psData []byte
			if gp.hasPS {
				psData = st.dxbcBlobs[gp.psHash]
			}
			if len(msData) < 32 {
				st.mu.Unlock()
				return
			}
			st.meshInFlight[meshKey] = struct{}{}
			st.mu.Unlock()
			go func() {
				defer func() {
					st.mu.Lock()
					delete(st.meshInFlight, meshKey)
					st.mu.Unlock()
				}()
				if uiOnlyFast {
					return
				}
				meshCompileSem <- struct{}{}
				defer func() {
					time.Sleep(2 * time.Millisecond)
					<-meshCompileSem
				}()
				for pendingGfx.Load() > 0 {
					time.Sleep(2 * time.Millisecond)
				}
				st.mu.Lock()
				if cachedM, ok := st.meshPSOCache[meshKey]; ok && cachedM.hostPSO != 0 {
					gp.hostPSO = cachedM.hostPSO
					gp.isDXIL = true
					gp.vsCBSlot = cachedM.vsCBSlot
					gp.psCBSlot = cachedM.psCBSlot
					gp.psSRVSlots = cachedM.psSRVSlots
					gp.psSRVCount = cachedM.psSRVCount
					st.mu.Unlock()
					st.meshCacheHits.Add(1)
					return
				}
				st.mu.Unlock()
				msC, err := shader.ParseDXBC(msData)
				if err != nil {
					return
				}
				msProgs, err := shader.ExtractNativePrograms(msC)
				if err != nil || len(msProgs) == 0 {
					return
				}
				msProg := msProgs[0]
				for _, p := range msProgs {
					if p.Stage == shader.StageMS || p.Stage == shader.StageGS {
						msProg = p
						break
					}
				}
				msProg.Stage = shader.StageMS
				msDX, merr := shader.EmitDXILCached(msData, msC, msProg)
				if merr != nil || msDX == nil || len(msDX.Bytecode) == 0 {
					return
				}
				var psBC []byte
				var psDX *shader.EmittedDXIL
				if len(psData) >= 32 {
					if psC, perr := shader.ParseDXBC(psData); perr == nil {
						if psProgs, perr := shader.ExtractNativePrograms(psC); perr == nil && len(psProgs) > 0 {
							if out, perr := shader.EmitDXILCached(psData, psC, psProgs[0]); perr == nil && out != nil {
								psDX = out
								psBC = out.Bytecode
							}
						}
					}
				}
				hPSO, cerr := gpu.CreateHostMeshPSOFromDXIL(msDX.Bytecode, psBC, gp.blend)
				if cerr != nil || hPSO == 0 {
					if gfxDXILWarns.Add(1) <= 12 {
						slog.Warn("Mesh PSO DXIL SM 6.6 rejeté", "guestPSO", fmt.Sprintf("0x%X", psoObj),
							"ms", fmt.Sprintf("%d/%d ins (%dB)", msDX.LoweredInsts, msDX.TotalInsts, len(msDX.Bytecode)),
							"psLen", len(psBC), "err", cerr)
					}
					return
				}
				entry := compiledGfxEntry{
					hostPSO:  hPSO,
					isDXIL:   true,
					vsCBSlot: msDX.CBDescriptorSlot,
				}
				if psDX != nil {
					entry.psCBSlot = psDX.CBDescriptorSlot
					entry.psSRVCount = len(psDX.SRVDescriptorSlots)
					if entry.psSRVCount > 4 {
						entry.psSRVCount = 4
					}
					for i := 0; i < entry.psSRVCount; i++ {
						entry.psSRVSlots[i] = psDX.SRVDescriptorSlots[i]
					}
				}
				st.mu.Lock()
				gp.hostPSO = entry.hostPSO
				gp.isDXIL = true
				gp.vsCBSlot = entry.vsCBSlot
				gp.psCBSlot = entry.psCBSlot
				gp.psSRVCount = entry.psSRVCount
				gp.psSRVSlots = entry.psSRVSlots
				st.meshPSOCache[meshKey] = entry
				st.mu.Unlock()
				st.compiledMesh.Add(1)
				gpu.ReportWorldShaderCompiled()
				slog.Info("Mesh PSO RDNA2->DXIL SM 6.6 pur Go compilé",
					"guestPSO", fmt.Sprintf("0x%X", psoObj),
					"hostPSO", fmt.Sprintf("0x%X", hPSO),
					"ms", fmt.Sprintf("%d/%d ins (%dB)", msDX.LoweredInsts, msDX.TotalInsts, len(msDX.Bytecode)),
					"psLen", len(psBC),
					"missing", msDX.MissingOps)
			}()
			return
		}
		if !gp.hasVS {
			return
		}
		psoKey := makeGfxPSOKey(gp)
		st.mu.Lock()
		if cached, ok := st.gfxPSOCache[psoKey]; ok && cached.hostPSO != 0 {
			gp.hostPSO = cached.hostPSO
			gp.isDXIL = cached.isDXIL
			gp.vsCBSlot = cached.vsCBSlot
			gp.psCBSlot = cached.psCBSlot
			gp.psSRVSlots = cached.psSRVSlots
			gp.psSRVCount = cached.psSRVCount
			st.mu.Unlock()
			st.gfxCacheHits.Add(1)
			return
		}
		if _, busy := st.gfxInFlight[psoKey]; busy {
			st.mu.Unlock()
			gp.compiled.Store(false)
			return
		}
		vsData := st.dxbcBlobs[gp.vsHash]
		var psData []byte
		if gp.hasPS {
			psData = st.dxbcBlobs[gp.psHash]
		}
		if len(vsData) < 32 || (gp.hasPS && len(psData) < 32) {
			st.mu.Unlock()
			return
		}
		st.gfxInFlight[psoKey] = struct{}{}
		st.mu.Unlock()
		releaseGfxInFlight := func() {
			st.mu.Lock()
			delete(st.gfxInFlight, psoKey)
			st.mu.Unlock()
		}
		runGraphicsCompile := func(is3DPhase bool, asyncLarge bool) {
			// Revérifie le cache mémoire après attente dans le sémaphore (plusieurs variantes PSO peuvent partager la même clé).
			st.mu.Lock()
			if cached, ok := st.gfxPSOCache[psoKey]; ok && cached.hostPSO != 0 {
				gp.hostPSO = cached.hostPSO
				gp.isDXIL = cached.isDXIL
				gp.vsCBSlot = cached.vsCBSlot
				gp.psCBSlot = cached.psCBSlot
				gp.psSRVSlots = cached.psSRVSlots
				gp.psSRVCount = cached.psSRVCount
				st.mu.Unlock()
				st.gfxCacheHits.Add(1)
				return
			}
			st.mu.Unlock()
			if gpuTrace {
				slog.Info("GPU_TRACE Active PSO bound",
					"pso", fmt.Sprintf("0x%X", psoObj),
					"vs", describeDXBCBytes(vsData),
					"ps", describeDXBCBytes(psData),
				)
			}
			vsC, err := shader.ParseDXBC(vsData)
			if err != nil {
				gp.failReason = "parseVS"
				slog.Warn("ParseDXBC VS échoué", "pso", fmt.Sprintf("0x%X", psoObj), "err", err)
				return
			}
			vsProgs, err := shader.ExtractNativePrograms(vsC)
			if err != nil || len(vsProgs) == 0 {
				gp.failReason = "noVSProg"
				return
			}
			// Passes profondeur / shadow-map sans Pixel Shader (VS seul) -> DXIL SM 6.6 direct !
			if !gp.hasPS {
				vsDX, verr := shader.EmitDXILCached(vsData, vsC, vsProgs[0])
				if verr != nil || vsDX == nil || len(vsDX.Bytecode) == 0 {
					return
				}
				var dxElems []gpu.HostInputElement
				if len(gp.inputElems) > 0 {
					dxElems = gp.inputElems
				} else {
					for _, el := range vsDX.InputElements {
						dxElems = append(dxElems, gpu.HostInputElement{
							SemanticName:  el.SemanticName,
							SemanticIndex: el.SemanticIndex,
							Format:        el.DXGIFormat(),
						})
					}
				}
				if hPSO, cerr := gpu.CreateHostPSOFromDXIL(vsDX.Bytecode, nil, dxElems, gp.blend); cerr == nil && hPSO != 0 {
					entry := compiledGfxEntry{
						hostPSO:  hPSO,
						isDXIL:   true,
						vsCBSlot: vsDX.CBDescriptorSlot,
					}
					st.mu.Lock()
					gp.hostPSO = hPSO
					gp.isDXIL = true
					gp.vsCBSlot = vsDX.CBDescriptorSlot
					st.gfxPSOCache[psoKey] = entry
					st.mu.Unlock()
					st.compiledGfx.Add(1)
					gpu.ReportWorldShaderCompiled()
				}
				return
			}
			psC, err := shader.ParseDXBC(psData)
			if err != nil {
				gp.failReason = "parsePS"
				slog.Warn("ParseDXBC PS échoué", "pso", fmt.Sprintf("0x%X", psoObj), "err", err)
				return
			}
			psProgs, err := shader.ExtractNativePrograms(psC)
			if err != nil || len(psProgs) == 0 {
				gp.failReason = "noPSProg"
				return
			}
			// Pour les shaders 3D (sans InputLayout Scaleform/UI ou gros shaders > 512 octets de code RDNA2),
			// traduire directement RDNA2 -> DXIL SM 6.6 en pur Go (SSA + cache disque, zéro FXC/DXC, 256 VGPRs & Bindless).
			// Les petits shaders UI/Scaleform/Artworks restent sur le chemin HLSL éprouvé.
			is3DShader := (is3DPhase && (len(gp.inputElems) == 0 || len(vsProgs[0].Code) > 512 || len(psProgs[0].Code) > 512)) ||
				len(vsProgs[0].Code) > 1024 || len(psProgs[0].Code) > 1024
			if is3DShader {
				vsDX, verr := shader.EmitDXILCached(vsData, vsC, vsProgs[0])
				psDX, perr := shader.EmitDXILCached(psData, psC, psProgs[0])
				if verr != nil || perr != nil {
					if gfxDXILWarns.Add(1) <= 12 {
						slog.Warn("EmitDXIL 3D Graphics échoué", "pso", fmt.Sprintf("0x%X", psoObj), "verr", verr, "perr", perr)
					}
				}
				if verr == nil && perr == nil && vsDX != nil && psDX != nil && len(vsDX.Bytecode) > 0 && len(psDX.Bytecode) > 0 {
					var dxElems []gpu.HostInputElement
					if len(gp.inputElems) > 0 {
						dxElems = gp.inputElems
					} else {
						for _, el := range vsDX.InputElements {
							dxElems = append(dxElems, gpu.HostInputElement{
								SemanticName:  el.SemanticName,
								SemanticIndex: el.SemanticIndex,
								Format:        el.DXGIFormat(),
							})
						}
					}
					if hPSO, cerr := gpu.CreateHostPSOFromDXIL(vsDX.Bytecode, psDX.Bytecode, dxElems, gp.blend); cerr == nil && hPSO != 0 {
						entry := compiledGfxEntry{
							hostPSO:    hPSO,
							isDXIL:     true,
							vsCBSlot:   vsDX.CBDescriptorSlot,
							psCBSlot:   psDX.CBDescriptorSlot,
							psSRVCount: len(psDX.SRVDescriptorSlots),
						}
						if entry.psSRVCount > 4 {
							entry.psSRVCount = 4
						}
						for i := 0; i < entry.psSRVCount; i++ {
							entry.psSRVSlots[i] = psDX.SRVDescriptorSlots[i]
						}
						st.mu.Lock()
						gp.hostPSO = entry.hostPSO
						gp.isDXIL = true
						gp.vsCBSlot = entry.vsCBSlot
						gp.psCBSlot = entry.psCBSlot
						gp.psSRVCount = entry.psSRVCount
						gp.psSRVSlots = entry.psSRVSlots
						st.gfxPSOCache[psoKey] = entry
						st.mu.Unlock()
						st.compiledGfx.Add(1)
						gpu.ReportWorldShaderCompiled()
						slog.Info("PSO RDNA2->DXIL SM 6.6 pur Go compilé",
							"guestPSO", fmt.Sprintf("0x%X", psoObj),
							"hostPSO", fmt.Sprintf("0x%X", hPSO),
							"vs", fmt.Sprintf("%d/%d ins (%dB)", vsDX.LoweredInsts, vsDX.TotalInsts, len(vsDX.Bytecode)),
							"ps", fmt.Sprintf("%d/%d ins (%dB)", psDX.LoweredInsts, psDX.TotalInsts, len(psDX.Bytecode)),
						)
						return
					} else if cerr != nil {
						slog.Warn("DXIL SM 6.6 rejeté, repli HLSL", "pso", fmt.Sprintf("0x%X", psoObj),
							"vs", fmt.Sprintf("%d/%d", vsDX.LoweredInsts, vsDX.TotalInsts),
							"ps", fmt.Sprintf("%d/%d", psDX.LoweredInsts, psDX.TotalInsts),
							"err", cerr)
					}
				}
			}
			vsOut, err := shader.EmitHLSL(vsC, vsProgs[0])
			if err != nil {
				gp.failReason = "emitHLSL_VS"
				return
			}
			psOut, err := shader.EmitHLSL(psC, psProgs[0])
			if err != nil {
				gp.failReason = "emitHLSL_PS"
				return
			}
			var inElems []gpu.HostInputElement
			if len(gp.inputElems) > 0 {
				inElems = gp.inputElems
			} else {
				for _, el := range vsOut.InputElements {
					inElems = append(inElems, gpu.HostInputElement{
						SemanticName:  el.SemanticName,
						SemanticIndex: el.SemanticIndex,
						Format:        el.DXGIFormat(),
					})
				}
			}
			finishGraphicsPSO := func() {
				var hPSO uintptr
				var cerr error
				isGammaComposite := vsOut.TotalInsts == 45 && psOut.TotalInsts >= 60 && len(psOut.SRVDescriptorSlots) == 1
				if isGammaComposite {
					// Le VS 45/45 lit une 2e matrice CBV absente ; on l'associe à un VS triangle plein écran
					// tout en exécutant le vrai PS 70/70 recompilé (courbe gamma / luminosité).
					fsVS := buildFullscreenCompositeVS(psC)
					opaqueBlend := &gpu.HostBlendState{
						BlendEnable: false, SrcBlend: 2, DestBlend: 1, BlendOp: 1,
						SrcBlendAlpha: 2, DestBlendAlpha: 1, BlendOpAlpha: 1, WriteMask: 0x0F,
					}
					hPSO, cerr = gpu.CompileHostPSOWithBlend(fsVS, "VSMain", psOut.Source, psOut.EntryPoint, nil, opaqueBlend)
					if cerr == nil && hPSO != 0 {
						gpu.RegisterGammaCompositePSO(hPSO)
						slog.Info("PSO composite gamma/luminosité plein écran activé (PS réel 70/70)", "guestPSO", fmt.Sprintf("0x%X", psoObj), "hostPSO", fmt.Sprintf("0x%X", hPSO))
					}
				} else {
					hPSO, cerr = gpu.CompileHostPSOWithBlend(vsOut.Source, vsOut.EntryPoint, psOut.Source, psOut.EntryPoint, inElems, gp.blend)
				}
				if cerr != nil {
					gp.failReason = "fxcFail"
					slog.Warn("Recompilation PSO RDNA2->HLSL->D3D12 échouée (repli actif)", "pso", fmt.Sprintf("0x%X", psoObj), "err", cerr)
					return
				}
				entry := compiledGfxEntry{
					hostPSO:    hPSO,
					isDXIL:     false,
					vsCBSlot:   vsOut.CBDescriptorSlot,
					psCBSlot:   psOut.CBDescriptorSlot,
					psSRVCount: len(psOut.SRVDescriptorSlots),
				}
				if entry.psSRVCount > 4 {
					entry.psSRVCount = 4
				}
				for i := 0; i < entry.psSRVCount; i++ {
					entry.psSRVSlots[i] = psOut.SRVDescriptorSlots[i]
				}
				st.mu.Lock()
				gp.hostPSO = entry.hostPSO
				gp.vsCBSlot = entry.vsCBSlot
				gp.psCBSlot = entry.psCBSlot
				gp.psSRVCount = entry.psSRVCount
				gp.psSRVSlots = entry.psSRVSlots
				st.gfxPSOCache[psoKey] = entry
				st.mu.Unlock()
				st.compiledGfx.Add(1)
				gpu.ReportWorldShaderCompiled()
				blendDesc := "default"
				if gp.blend != nil {
					blendDesc = fmt.Sprintf("en=%v src=%d dst=%d op=%d", gp.blend.BlendEnable, gp.blend.SrcBlend, gp.blend.DestBlend, gp.blend.BlendOp)
				}
				ilDescStr := "none"
				if len(gp.inputElems) > 0 {
					var parts []string
					for _, el := range gp.inputElems {
						parts = append(parts, fmt.Sprintf("%s%d:fmt%d@%d/s%d", el.SemanticName, el.SemanticIndex, el.Format, el.AlignedByteOffset, el.InputSlot))
					}
					ilDescStr = strings.Join(parts, ",")
				}
				slog.Info("PSO RDNA2 recompilé en ID3D12PipelineState matériel",
					"guestPSO", fmt.Sprintf("0x%X", psoObj),
					"hostPSO", fmt.Sprintf("0x%X", hPSO),
					"vs", fmt.Sprintf("%d/%d ins", vsOut.LoweredInsts, vsOut.TotalInsts),
					"ps", fmt.Sprintf("%d/%d ins", psOut.LoweredInsts, psOut.TotalInsts),
					"missingPS", psOut.MissingOps,
					"blend", blendDesc,
					"guestIL", ilDescStr,
					"vsCBSlot", vsOut.CBDescriptorSlot,
					"psCBSlot", psOut.CBDescriptorSlot,
					"psSRVs", psOut.SRVDescriptorSlots,
				)
				if dumpFrame {
					_ = os.WriteFile(fmt.Sprintf("%s\\astral_pso_%X_vs.hlsl", os.TempDir(), hPSO), []byte(vsOut.Source), 0o644)
					_ = os.WriteFile(fmt.Sprintf("%s\\astral_pso_%X_ps.hlsl", os.TempDir(), hPSO), []byte(psOut.Source), 0o644)
				}
			}
			if asyncLarge && vsOut.TotalInsts+psOut.TotalInsts > 160 {
				pendingGfx.Add(1)
				go func() {
					defer pendingGfx.Add(-1)
					gfxCompileSem <- struct{}{}
					defer func() { <-gfxCompileSem }()
					finishGraphicsPSO()
				}()
			} else {
				finishGraphicsPSO()
			}
			if gpuTrace {
				slog.Info("GPU_TRACE PSO missing ops", "guestPSO", fmt.Sprintf("0x%X", psoObj), "vsMissing", vsOut.MissingOps, "psMissing", psOut.MissingOps)
			}
		}
		// En phase 3D (> 5000 draws), JAMAIS de compilation synchrone sur le thread du jeu :
		// les variantes déjà connues résolvent en 50 ns via gfxPSOCache, les nouveaux shaders
		// compilent en parallèle dans le pool Graphics dédié sans jamais bloquer PresentX ni l'audio Opus !
		if st.drawCalls.Load() > 5000 {
			pendingGfx.Add(1)
			go func() {
				defer pendingGfx.Add(-1)
				defer releaseGfxInFlight()
				gfxCompileSem <- struct{}{}
				defer func() {
					time.Sleep(2 * time.Millisecond)
					<-gfxCompileSem
				}()
				runGraphicsCompile(true, false)
			}()
		} else {
			defer releaseGfxInFlight()
			runGraphicsCompile(false, true)
		}
	}
	var nilGPLogs atomic.Int32
	bindPSOOnList = func(cmdList, pso uintptr) {
		if pso == 0 {
			return
		}
		st.mu.Lock()
		gp := st.psos[pso]
		st.mu.Unlock()
		if gp == nil {
			if nilGPLogs.Add(1) <= 10 {
				slog.Warn("bindPSOOnList: PSO inconnu (nilGP)", "pso", fmt.Sprintf("0x%X", pso))
			}
			return
		}
		if gp != nil {
			if gp.compiled.CompareAndSwap(false, true) {
				compileGuestPSO(pso, gp)
			}
			st.mu.Lock()
			ls := st.getListStateLocked(cmdList)
			if gp.hasCS && !gp.hasVS && !gp.hasMS {
				ls.csGuestPSO = gp
				ls.hostCSPSO = gp.hostPSO
			} else if gp.hasMS {
				ls.meshGuestPSO = gp
				ls.hostMeshPSO = gp.hostPSO
			} else {
				ls.gfxGuestPSO = gp
				ls.hostPSO = gp.hostPSO
				ls.isDXIL = gp.isDXIL
				ls.cbSlot = gp.vsCBSlot
				ls.psCBSlot = gp.psCBSlot
				ls.psSRVSlots = gp.psSRVSlots
				ls.psSRVCount = gp.psSRVCount
			}
			st.mu.Unlock()
		}
	}
	cbListSetPSO := syscall.NewCallback(func(this, pso uintptr) uintptr {
		t0 := time.Now()
		defer func() { st.profSetPSONs.Add(time.Since(t0).Nanoseconds()) }()
		inSetPSO.Store(true)
		defer inSetPSO.Store(false)
		listSlotHits[25].Add(1)
		bindPSOOnList(this, pso)
		return 0
	})
	cbListSetRootTable := syscall.NewCallback(func(this, rootIdx, baseDesc uintptr) uintptr {
		t0 := time.Now()
		defer func() { st.profSetRootNs.Add(time.Since(t0).Nanoseconds()) }()
		listSlotHits[36].Add(1)
		if baseDesc >= 0x10000 && baseDesc < 0x800000000000 {
			// Vérification unique de la plage lisible (1 seul VirtualQuery au lieu de 8 par appel sur 104 000 appels).
			maxSlots := uintptr(guestReadableLen(baseDesc, 16*32) / 32)
			if maxSlots > 16 {
				maxSlots = 16
			}
			if maxSlots == 0 {
				return 0
			}
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			// Propage l'offset en octets dans le heap bindless vers UserData[rootIdx] pour les shaders DXIL SM 6.6
			udOff := st.rootParamOffLocked(ls.gfxRootSig, uint32(rootIdx))
			if udOff < 64 {
				tblCount := uint32(64)
				if rootIdx == 0 {
					tblCount = 256 // Table 0 globale (offsets jusqu'à +0x1460 = slot 163+)
				}
				ls.gfxUserData[udOff] = gpu.AllocHostBindlessTable(baseDesc, tblCount)
			}
			foundSRV := false
			for s := uintptr(0); s < maxSlots; s++ {
				slotPtr := baseDesc + s*32
				tag := *(*uint32)(osPtr(slotPtr))
				switch tag {
				case 0x43425631: // "CBV1" : { tag u32, _pad u32, BufferLocation u64 (+8), SizeInBytes u32 (+16) }
					cbVA := *(*uintptr)(osPtr(slotPtr + 8))
					cbSz := *(*uint32)(osPtr(slotPtr + 16))
					if cbVA >= 0x10000 && cbVA < 0x800000000000 {
						ls.cbvSlots[s].va = cbVA
						ls.cbvSlots[s].size = cbSz
						if s == 0 {
							ls.rootVA = cbVA
							ls.rootSize = cbSz
						}
					}
				case 0x53525632: // "SRV2"
					dim := *(*uint32)(osPtr(slotPtr + 24))
					va := *(*uint64)(osPtr(slotPtr + 8))
					w := *(*uint32)(osPtr(slotPtr + 16))
					h := *(*uint32)(osPtr(slotPtr + 20))
					fmtID := *(*uint32)(osPtr(slotPtr + 4))
					rawSwz := *(*uint32)(osPtr(slotPtr + 28))
					swz := rawSwz & 0xFFFF
					mipLevels := rawSwz >> 16
					if (dim == 2 || dim == 3) && va >= 0x10000 && va < 0x800000000000 && w > 0 {
						if h == 0 {
							h = 1
						}
						tx := &gpu.HostTextureUpload{
							GuestVA:   va,
							Width:     w,
							Height:    h,
							MipLevels: mipLevels,
							Format:    fmtID,
							Swizzle:   swz,
						}
						ls.srvSlots[s] = tx
						if !foundSRV {
							ls.srvVA = va
							ls.srvTex = tx
							foundSRV = true
						}
					}
				}
			}
			st.mu.Unlock()
		}
		return 0
	})
	cbListSetRootCBV := syscall.NewCallback(func(this, rootIdx, gpuVA uintptr) uintptr {
		c := listSlotHits[42].Add(1)
		if gpuVA >= 0x10000 && gpuVA < 0x800000000000 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			ls.rootVA = gpuVA
			ls.rootSize = 4096
			if rootIdx < 8 {
				ls.cbvSlots[rootIdx].va = gpuVA
				ls.cbvSlots[rootIdx].size = 4096
			}
			udOff := st.rootParamOffLocked(ls.gfxRootSig, uint32(rootIdx))
			if udOff+1 < 64 {
				ls.gfxUserData[udOff] = uint32(gpuVA)
				ls.gfxUserData[udOff+1] = uint32(uint64(gpuVA) >> 32)
			}
			st.mu.Unlock()
			gpu.RegisterHostGPUBufferPriority(uint64(gpuVA), 16384)
		}
		if gpuTrace && c <= 8 {
			slog.Info("GPU_TRACE SetGraphicsRootCBV", "n", c, "rootIdx", uint32(rootIdx), "gpuVA", fmt.Sprintf("0x%X", gpuVA))
		}
		return 0
	})
	cbListSetRootSRV := syscall.NewCallback(func(this, rootIdx, gpuVA uintptr) uintptr {
		c := listSlotHits[44].Add(1)
		if gpuVA >= 0x10000 && gpuVA < 0x800000000000 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			if ls.rootVA == 0 {
				ls.rootVA = gpuVA
			}
			udOff := st.rootParamOffLocked(ls.gfxRootSig, uint32(rootIdx))
			if udOff+1 < 64 {
				ls.gfxUserData[udOff] = uint32(gpuVA)
				ls.gfxUserData[udOff+1] = uint32(uint64(gpuVA) >> 32)
			}
			st.mu.Unlock()
			gpu.RegisterHostGPUBufferPriority(uint64(gpuVA), 65536)
		}
		if gpuTrace && c <= 8 {
			slog.Info("GPU_TRACE SetGraphicsRootSRV", "n", c, "rootIdx", uint32(rootIdx), "gpuVA", fmt.Sprintf("0x%X", gpuVA))
		}
		return 0
	})
	cbListSetVB := syscall.NewCallback(func(this, startSlot, numViews, viewsPtr uintptr) uintptr {
		c := listSlotHits[48].Add(1)
		nv := uint32(numViews)
		ss := uint32(startSlot)
		if nv > 0 && nv <= 16 && viewsPtr >= 0x10000 {
			// D3D12_VERTEX_BUFFER_VIEW (16 octets) : { BufferLocation u64 (+0), SizeInBytes u32 (+8), StrideInBytes u32 (+12) }
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			for i := uint32(0); i < nv; i++ {
				slot := ss + i
				vp := viewsPtr + uintptr(i)*16
				loc := *(*uint64)(osPtr(vp + 0))
				sz := *(*uint32)(osPtr(vp + 8))
				stride := *(*uint32)(osPtr(vp + 12))
				if loc >= 0x10000 && loc < 0x800000000000 && sz > 0 {
					gpu.RegisterHostGPUBuffer(loc, uint64(sz))
				}
				if slot == 0 {
					if loc >= 0x10000 && loc < 0x800000000000 && sz > 0 && stride > 0 {
						ls.vbVA = uintptr(loc)
						ls.vbSize = sz
						ls.vbStride = stride
					}
					if gpuTrace && c <= 8 {
						slog.Info("GPU_TRACE IASetVertexBuffers", "n", c, "slot", slot, "views", nv, "va", fmt.Sprintf("0x%X", loc), "size", sz, "stride", stride)
					}
				} else if slot >= 1 && slot <= 3 {
					if loc >= 0x10000 && loc < 0x800000000000 && sz > 0 && stride > 0 {
						ls.extraVBs[slot-1].va = uintptr(loc)
						ls.extraVBs[slot-1].size = sz
						ls.extraVBs[slot-1].stride = stride
					} else {
						ls.extraVBs[slot-1].va = 0
						ls.extraVBs[slot-1].size = 0
						ls.extraVBs[slot-1].stride = 0
					}
				}
			}
			st.mu.Unlock()
		}
		return 0
	})
	cbListSetIB := syscall.NewCallback(func(this, viewPtr uintptr) uintptr {
		listSlotHits[47].Add(1)
		if viewPtr >= 0x10000 {
			loc := *(*uint64)(osPtr(viewPtr + 0))
			sz := *(*uint32)(osPtr(viewPtr + 8))
			ibFmt := *(*uint32)(osPtr(viewPtr + 12))
			if loc >= 0x10000 && loc < 0x800000000000 && sz > 0 {
				st.mu.Lock()
				ls := st.getListStateLocked(this)
				ls.ibVA = uintptr(loc)
				ls.ibSize = sz
				ls.ibFormat = ibFmt
				st.mu.Unlock()
				gpu.RegisterHostGPUBuffer(loc, uint64(sz))
			}
		}
		return 0
	})
	cbListSetTopo := syscall.NewCallback(func(this, topo uintptr) uintptr {
		listSlotHits[20].Add(1)
		st.mu.Lock()
		ls := st.getListStateLocked(this)
		ls.topology = uint32(topo)
		st.mu.Unlock()
		return 0
	})
	cbListSetRTVs := syscall.NewCallback(func(this, numRTVs, rtvsPtr, single, dsvPtr uintptr) uintptr {
		listSlotHits[50].Add(1)
		nr := uint32(numRTVs)
		hasDSV := dsvPtr >= 0x10000 && dsvPtr < 0x800000000000
		if nr > 0 && nr <= 8 && rtvsPtr >= 0x10000 && rtvsPtr < 0x800000000000 {
			st.mu.Lock()
			resolveRTV := func(h uintptr) (uint64, uint32, uint32) {
				var res uintptr
				if r, ok := st.rtvResources[h]; ok {
					res = r
				} else if h >= 0x10000 && h < 0x800000000000 && *(*uint32)(osPtr(h)) == 0x52545631 {
					res = *(*uintptr)(osPtr(h + 8))
				}
				if res != 0 {
					var w, ht uint32
					if d, ok := st.resDescs[res]; ok {
						w, ht = uint32(d.Width), d.Height
					}
					return st.resGPUAddrs[res], w, ht
				}
				return 0, 0, 0
			}
			baseH := *(*uintptr)(osPtr(rtvsPtr))
			var vas [4]uint64
			var w0, h0 uint32
			for i := uint32(0); i < nr && i < 4; i++ {
				var h uintptr
				if single != 0 {
					h = baseH + uintptr(i)*32
				} else {
					h = *(*uintptr)(osPtr(rtvsPtr + uintptr(i)*8))
				}
				va, w, ht := resolveRTV(h)
				vas[i] = va
				if i == 0 {
					w0, h0 = w, ht
				}
				if va != 0 {
					st.rtvSeenVAs[va] = true
				}
			}
			ls := st.getListStateLocked(this)
			var dsvVA uint64
			if hasDSV {
				dsvH := *(*uintptr)(osPtr(dsvPtr))
				if dsvH >= 0x10000 && dsvH < 0x800000000000 && isGuestReadable(dsvH, 16) && *(*uint32)(osPtr(dsvH)) == 0x44535631 {
					if dres := *(*uintptr)(osPtr(dsvH + 8)); dres != 0 {
						dsvVA = st.resGPUAddrs[dres]
					}
				}
			}
			ls.rtvCount = nr
			ls.rtvVA = vas[0]
			ls.rtvW = w0
			ls.rtvH = h0
			ls.extraRTVVAs = [3]uint64{vas[1], vas[2], vas[3]}
			ls.hasDSV = hasDSV
			ls.dsvVA = dsvVA
			st.mu.Unlock()
			return 0
		}
		st.mu.Lock()
		ls := st.getListStateLocked(this)
		var dsvVA uint64
		var dsvW, dsvH uint32
		if hasDSV {
			dh := *(*uintptr)(osPtr(dsvPtr))
			if dh >= 0x10000 && dh < 0x800000000000 && isGuestReadable(dh, 16) && *(*uint32)(osPtr(dh)) == 0x44535631 {
				if dres := *(*uintptr)(osPtr(dh + 8)); dres != 0 {
					dsvVA = st.resGPUAddrs[dres]
					if dd, ok := st.resDescs[dres]; ok {
						dsvW, dsvH = uint32(dd.Width), dd.Height
					}
				}
			}
		}
		ls.rtvCount = nr
		ls.rtvVA = 0
		ls.rtvW = dsvW
		ls.rtvH = dsvH
		ls.extraRTVVAs = [3]uint64{}
		ls.hasDSV = hasDSV
		ls.dsvVA = dsvVA
		st.mu.Unlock()
		return 0
	})
	cbListClearDSV := syscall.NewCallback(func(this, dsvHandle, clearFlags, depthBits, stencil, numRects, rects uintptr) uintptr {
		listSlotHits[51].Add(1)
		st.mu.Lock()
		ls := st.getListStateLocked(this)
		dsvVA := ls.dsvVA
		dw, dh := ls.rtvW, ls.rtvH
		if dsvHandle >= 0x10000 && dsvHandle < 0x800000000000 && isGuestReadable(dsvHandle, 16) && *(*uint32)(osPtr(dsvHandle)) == 0x44535631 {
			if dres := *(*uintptr)(osPtr(dsvHandle + 8)); dres != 0 {
				dsvVA = st.resGPUAddrs[dres]
				if dd, ok := st.resDescs[dres]; ok {
					dw, dh = uint32(dd.Width), dd.Height
				}
			}
		}
		if len(st.listDraws[this]) < 4096 {
			// RAGE 9 utilise Reverse-Z (ClearDepth = 0.0)
			st.listDraws[this] = append(st.listDraws[this], gpu.HostDrawPass{
				IsDepthClear: true,
				ClearDepth:   0.0,
				DSVGuestVA:   dsvVA,
				TargetW:      dw,
				TargetH:      dh,
			})
		}
		st.mu.Unlock()
		return 0
	})
	cbListWrite32 := syscall.NewCallback(func(this, addr, val, flush, flags uintptr) uintptr {
		listSlotHits[71].Add(1)
		if addr >= 0x10000 && addr < 0x800000000000 {
			st.mu.Lock()
			st.listOps[this] = append(st.listOps[this], pendingListOp{kind: 0, dst: addr, val: uint64(uint32(val)), flags: uint32(flags)})
			st.mu.Unlock()
		}
		return 0
	})
	cbListWrite64 := syscall.NewCallback(func(this, addr, val, flush, flags uintptr) uintptr {
		listSlotHits[72].Add(1)
		if addr >= 0x10000 && addr < 0x800000000000 {
			st.mu.Lock()
			st.listOps[this] = append(st.listOps[this], pendingListOp{kind: 1, dst: addr, val: uint64(val), flags: uint32(flags)})
			st.mu.Unlock()
		}
		return 0
	})
	cbListCopyBufRegion := syscall.NewCallback(func(this, dstRes, dstOff, srcRes, srcOff, numBytes uintptr) uintptr {
		listSlotHits[15].Add(1)
		n := uint64(numBytes)
		if n == 0 || n > (64<<20) || dstRes == 0 || srcRes == 0 {
			return 0
		}
		st.mu.Lock()
		dstVA := st.resGPUAddrs[dstRes]
		srcVA := st.resGPUAddrs[srcRes]
		if dstVA >= 0x10000 && srcVA >= 0x10000 {
			st.listOps[this] = append(st.listOps[this], pendingListOp{
				kind: 2,
				dst:  uintptr(dstVA + uint64(dstOff)),
				src:  uintptr(srcVA + uint64(srcOff)),
				size: n,
			})
		}
		st.mu.Unlock()
		return 0
	})
	cbListCopyResource := syscall.NewCallback(func(this, dstRes, srcRes, flags uintptr) uintptr {
		listSlotHits[86].Add(1)
		if dstRes == 0 || srcRes == 0 {
			return 0
		}
		st.mu.Lock()
		dstVA := st.resGPUAddrs[dstRes]
		srcVA := st.resGPUAddrs[srcRes]
		d := st.resDescs[srcRes]
		var sz uint64
		if d.Dimension == 1 {
			sz = d.Width
		} else if d.Width > 0 && d.Height > 0 {
			bpe, blk, _ := gpu.DXGIFormatMetrics(d.Format)
			if blk > 0 && bpe > 0 {
				sz = ((d.Width + uint64(blk) - 1) / uint64(blk)) * ((uint64(d.Height) + uint64(blk) - 1) / uint64(blk)) * uint64(bpe)
			}
		}
		if sz > 0 && sz <= (64<<20) && dstVA >= 0x10000 && srcVA >= 0x10000 {
			st.listOps[this] = append(st.listOps[this], pendingListOp{kind: 2, dst: uintptr(dstVA), src: uintptr(srcVA), size: sz})
		}
		st.mu.Unlock()
		return 0
	})
	cbListSetCSRootSig := syscall.NewCallback(func(this, sig uintptr) uintptr {
		listSlotHits[33].Add(1)
		st.mu.Lock()
		st.getListStateLocked(this).csRootSig = sig
		st.mu.Unlock()
		return 0
	})
	cbListSetGfxRootSig := syscall.NewCallback(func(this, sig uintptr) uintptr {
		listSlotHits[34].Add(1)
		st.mu.Lock()
		st.getListStateLocked(this).gfxRootSig = sig
		st.mu.Unlock()
		return 0
	})
	cbListSetGfxRootConst := syscall.NewCallback(func(this, rootIdx, srcData, dstOff uintptr) uintptr {
		listSlotHits[38].Add(1)
		st.mu.Lock()
		ls := st.getListStateLocked(this)
		off := uint32(dstOff)
		var idx uint32
		if off < 2 {
			idx = uint32(rootIdx)*2 + off
		} else if off < 8 && uint32(rootIdx) < 8 {
			idx = 16 + uint32(rootIdx)*6 + (off - 2)
		} else {
			idx = 64
		}
		if idx < 64 {
			ls.gfxUserData[idx] = uint32(srcData)
		}
		st.mu.Unlock()
		return 0
	})
	cbListSetGfxRootConsts := syscall.NewCallback(func(this, rootIdx, numVals, srcPtr, dstOff uintptr) uintptr {
		listSlotHits[40].Add(1)
		cnt := uint32(numVals)
		if cnt > 0 && cnt <= 32 && srcPtr >= 0x10000 && srcPtr < 0x800000000000 && isGuestReadable(srcPtr, uint64(cnt)*4) {
			vals := unsafe.Slice((*uint32)(osPtr(srcPtr)), cnt)
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			for i := uint32(0); i < cnt; i++ {
				off := uint32(dstOff) + i
				var idx uint32
				if off < 2 {
					idx = uint32(rootIdx)*2 + off
				} else if off < 8 && uint32(rootIdx) < 8 {
					idx = 16 + uint32(rootIdx)*6 + (off - 2)
				} else {
					continue
				}
				if idx < 64 {
					ls.gfxUserData[idx] = vals[i]
				}
			}
			st.mu.Unlock()
		}
		return 0
	})
	cbListSetCSRootConst := syscall.NewCallback(func(this, rootIdx, srcData, dstOff uintptr) uintptr {
		listSlotHits[37].Add(1)
		st.mu.Lock()
		ls := st.getListStateLocked(this)
		off := uint32(dstOff)
		var idx uint32
		if off < 2 {
			idx = uint32(rootIdx)*2 + off
		} else if off < 8 && uint32(rootIdx) < 8 {
			idx = 16 + uint32(rootIdx)*6 + (off - 2)
		} else {
			idx = 64
		}
		if idx < 64 {
			ls.csUserData[idx] = uint32(srcData)
		}
		st.mu.Unlock()
		return 0
	})
	cbListSetCSRootConsts := syscall.NewCallback(func(this, rootIdx, numVals, srcPtr, dstOff uintptr) uintptr {
		listSlotHits[39].Add(1)
		cnt := uint32(numVals)
		if cnt > 0 && cnt <= 32 && srcPtr >= 0x10000 && srcPtr < 0x800000000000 && isGuestReadable(srcPtr, uint64(cnt)*4) {
			vals := unsafe.Slice((*uint32)(osPtr(srcPtr)), cnt)
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			for i := uint32(0); i < cnt; i++ {
				off := uint32(dstOff) + i
				var idx uint32
				if off < 2 {
					idx = uint32(rootIdx)*2 + off
				} else if off < 8 && uint32(rootIdx) < 8 {
					idx = 16 + uint32(rootIdx)*6 + (off - 2)
				} else {
					continue
				}
				if idx < 64 {
					ls.csUserData[idx] = vals[i]
				}
			}
			st.mu.Unlock()
		}
		return 0
	})
	cbListSetComputeRootTable := syscall.NewCallback(func(this, rootIdx, baseDesc uintptr) uintptr {
		listSlotHits[35].Add(1)
		if baseDesc >= 0x10000 && baseDesc < 0x800000000000 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			udOff := st.rootParamOffLocked(ls.csRootSig, uint32(rootIdx))
			if udOff < 64 {
				tblCount := uint32(64)
				if rootIdx == 0 {
					tblCount = 256
				}
				ls.csUserData[udOff] = gpu.AllocHostBindlessTable(baseDesc, tblCount)
			}
			for s := uintptr(0); s < 8; s++ {
				slotPtr := baseDesc + s*32
				if *(*uint32)(osPtr(slotPtr)) == 0x43425631 { // "CBV1"
					cbVA := *(*uintptr)(osPtr(slotPtr + 8))
					cbSz := *(*uint32)(osPtr(slotPtr + 16))
					if cbVA >= 0x10000 && cbVA < 0x800000000000 {
						ls.csRootVA = cbVA
						ls.csRootSize = cbSz
						break
					}
				}
			}
			st.mu.Unlock()
		}
		return 0
	})
	cbListSetComputeRootCBV := syscall.NewCallback(func(this, rootIdx, gpuVA uintptr) uintptr {
		listSlotHits[41].Add(1)
		if gpuVA >= 0x10000 && gpuVA < 0x800000000000 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			ls.csRootVA = gpuVA
			ls.csRootSize = 4096
			udOff := st.rootParamOffLocked(ls.csRootSig, uint32(rootIdx))
			if udOff+1 < 64 {
				ls.csUserData[udOff] = uint32(gpuVA)
				ls.csUserData[udOff+1] = uint32(uint64(gpuVA) >> 32)
			}
			st.mu.Unlock()
			gpu.RegisterHostGPUBufferPriority(uint64(gpuVA), 16384)
		}
		return 0
	})
	cbListSetComputeRootSRV := syscall.NewCallback(func(this, rootIdx, gpuVA uintptr) uintptr {
		listSlotHits[43].Add(1)
		if gpuVA >= 0x10000 && gpuVA < 0x800000000000 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			if ls.csRootVA == 0 {
				ls.csRootVA = gpuVA
				ls.csRootSize = 4096
			}
			udOff := st.rootParamOffLocked(ls.csRootSig, uint32(rootIdx))
			if udOff+1 < 64 {
				ls.csUserData[udOff] = uint32(gpuVA)
				ls.csUserData[udOff+1] = uint32(uint64(gpuVA) >> 32)
			}
			st.mu.Unlock()
			gpu.RegisterHostGPUBufferPriority(uint64(gpuVA), 65536)
		}
		return 0
	})
	cbListSetComputeRootUAV := syscall.NewCallback(func(this, rootIdx, gpuVA uintptr) uintptr {
		listSlotHits[45].Add(1)
		if gpuVA >= 0x10000 && gpuVA < 0x800000000000 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			udOff := st.rootParamOffLocked(ls.csRootSig, uint32(rootIdx))
			if udOff+1 < 64 {
				ls.csUserData[udOff] = uint32(gpuVA)
				ls.csUserData[udOff+1] = uint32(uint64(gpuVA) >> 32)
			}
			st.mu.Unlock()
			gpu.MarkHostUAVPages(uint64(gpuVA), 262144)
			gpu.RegisterHostGPUBufferPriority(uint64(gpuVA), 262144)
		}
		return 0
	})
	cbListSetRootUAV := syscall.NewCallback(func(this, rootIdx, gpuVA uintptr) uintptr {
		listSlotHits[46].Add(1)
		if gpuVA >= 0x10000 && gpuVA < 0x800000000000 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			udOff := st.rootParamOffLocked(ls.gfxRootSig, uint32(rootIdx))
			if udOff+1 < 64 {
				ls.gfxUserData[udOff] = uint32(gpuVA)
				ls.gfxUserData[udOff+1] = uint32(uint64(gpuVA) >> 32)
			}
			st.mu.Unlock()
			gpu.MarkHostUAVPages(uint64(gpuVA), 262144)
			gpu.RegisterHostGPUBufferPriority(uint64(gpuVA), 262144)
		}
		return 0
	})
	var indirectDrawOnce atomic.Bool
	var indirectMeshOnce atomic.Bool
	var meshDumpOnce atomic.Bool
	var indirectSkipLogs atomic.Int32
	cbListExecuteIndirect := syscall.NewCallback(func(this, sig, maxCount, argBuf, argOff, countBuf, countOff uintptr) uintptr {
		if uiOnlyFast {
			return 0
		}
		t0 := time.Now()
		defer func() { st.profIndirectNs.Add(time.Since(t0).Nanoseconds()) }()
		inIndirect.Store(true)
		defer inIndirect.Store(false)
		listSlotHits[61].Add(1)
		st.mu.Lock()
		cs, hasSig := st.cmdSigs[sig]
		argBase := st.resGPUAddrs[argBuf]
		var cntBase uint64
		if countBuf != 0 {
			cntBase = st.resGPUAddrs[countBuf]
		}
		st.mu.Unlock()
		if !hasSig || !cs.valid || (cs.kind != 0 && cs.kind != 1 && cs.kind != 2 && cs.kind != 10) || argBase == 0 {
			if indirectSkipLogs.Add(1) <= 8 {
				slog.Info("ID3D12GraphicsCommandListX!ExecuteIndirect ignoré",
					"sig", fmt.Sprintf("0x%X", sig), "hasSig", hasSig, "valid", cs.valid, "kind", cs.kind,
					"argBase", fmt.Sprintf("0x%X", argBase), "maxCount", uint32(maxCount))
			}
			return 0
		}
		argVA := argBase + uint64(argOff)
		if argVA < 0x10000 || argVA >= 0x800000000000 {
			return 0
		}
		cnt := uint32(maxCount)
		if cntBase >= 0x10000 && cntBase < 0x800000000000 {
			cntVA := cntBase + uint64(countOff)
			if isGuestReadable(uintptr(cntVA), 4) {
				c := *(*uint32)(osPtr(uintptr(cntVA)))
				if c < cnt {
					cnt = c
				}
			}
		}
		if cnt == 0 {
			if (cs.kind == 2 || cs.kind == 10) && uint32(maxCount) > 0 {
				// Le CountBuffer peut être rempli sur GPU par un Compute Shader de culling (0 en RAM CPU à l'enregistrement) :
				// conserver au moins 1 appel GPU-driven ExecuteIndirect.
				cnt = 1
			} else {
				return 0
			}
		}
		if cnt > 64 {
			cnt = 64
		}
		stride := uint64(cs.byteStride)
		if stride == 0 {
			if cs.kind == 1 {
				stride = 20
			} else {
				stride = 16
			}
		}
		// Vérification unique de la plage d'arguments (1 seul VirtualQuery au lieu de 64 dans la boucle sur 48 000 appels).
		elemNeed := uint64(20)
		if cs.kind == 0 {
			elemNeed = 16
		} else if cs.kind == 2 || cs.kind == 10 {
			elemNeed = 12
		}
		totalSpan := uint64(cnt-1)*stride + uint64(cs.argOffset) + elemNeed
		availBytes := guestReadableLen(uintptr(argVA), totalSpan)
		if availBytes < uint64(cs.argOffset)+elemNeed {
			return 0
		}
		for i := uint32(0); i < cnt; i++ {
			offI := uint64(i)*stride + uint64(cs.argOffset)
			if offI+elemNeed > availBytes {
				break
			}
			ea := uintptr(argVA + offI)
			if cs.kind == 0 { // DRAW (16 octets)
				vtxCount := *(*uint32)(osPtr(ea + 0))
				instCount := *(*uint32)(osPtr(ea + 4))
				startVtx := *(*uint32)(osPtr(ea + 8))
				startInst := *(*uint32)(osPtr(ea + 12))
				if vtxCount > 0 && vtxCount <= 10_000_000 && instCount > 0 && instCount <= 100_000 {
					st.drawCalls.Add(1)
					recordDrawPass(this, false, vtxCount, instCount, startVtx, 0, startInst)
					if indirectDrawOnce.CompareAndSwap(false, true) {
						slog.Info("ID3D12GraphicsCommandListX!ExecuteIndirect actif", "kind", "DRAW", "count", cnt, "vtx", vtxCount, "inst", instCount)
					}
				}
			} else if cs.kind == 2 { // DISPATCH (12 octets)
				gx := *(*uint32)(osPtr(ea + 0))
				gy := *(*uint32)(osPtr(ea + 4))
				gz := *(*uint32)(osPtr(ea + 8))
				argAddr := argVA + offI
				gpu.RegisterHostGPUBufferPriority(argAddr, 65536)
				if gx > 65536 || gy > 65536 || gz > 65536 {
					gx, gy, gz = 0, 0, 0
				}
				st.dispatchCalls.Add(1)
				st.mu.Lock()
				ls := st.getListStateLocked(this)
				if ls.hostCSPSO != 0 && len(st.listDraws[this]) < 4096 {
					dp := gpu.HostDrawPass{
						IsCompute: true, MeshX: gx, MeshY: gy, MeshZ: gz, IndirectArgVA: argAddr, HostPSO: ls.hostCSPSO, UserData: ls.csUserData,
					}
					csVA, csSz := ls.csRootVA, ls.csRootSize
					if csVA < 0x10000 {
						csVA, csSz = ls.rootVA, ls.rootSize
					}
					if csVA >= 0x10000 {
						if csSz < 256 {
							csSz = 256
						}
						if csSz > 4096 {
							csSz = 4096
						}
						if isGuestReadable(csVA, uint64(csSz)) {
							dp.CBData = make([]byte, csSz)
							copy(dp.CBData, unsafe.Slice((*byte)(osPtr(csVA)), csSz))
						}
					}
					st.listDraws[this] = append(st.listDraws[this], dp)
				}
				st.mu.Unlock()
				if indirectDrawOnce.CompareAndSwap(false, true) {
					slog.Info("ID3D12GraphicsCommandListX!ExecuteIndirect actif (GPU-driven)", "kind", "DISPATCH", "count", cnt, "x", gx, "y", gy, "z", gz, "argVA", fmt.Sprintf("0x%X", argAddr))
				}
			} else if cs.kind == 10 { // DISPATCH_MESH (12 octets : x, y, z)
				gx := *(*uint32)(osPtr(ea + 0))
				gy := *(*uint32)(osPtr(ea + 4))
				gz := *(*uint32)(osPtr(ea + 8))
				argAddr := argVA + offI
				gpu.RegisterHostGPUBufferPriority(argAddr, 65536)
				if gx > 65536 || gy > 65536 || gz > 65536 {
					gx, gy, gz = 0, 0, 0
				}
				st.drawCalls.Add(1)
				st.mu.Lock()
				ls := st.getListStateLocked(this)
				if ls.hostMeshPSO == 0 && ls.meshGuestPSO != nil && ls.meshGuestPSO.hasMS {
					gp := ls.meshGuestPSO
					if gp.hostPSO == 0 {
						var mk [32]byte
						copy(mk[0:16], gp.msHash[:])
						if gp.hasPS {
							copy(mk[16:32], gp.psHash[:])
						}
						if cm, ok := st.meshPSOCache[mk]; ok && cm.hostPSO != 0 {
							gp.hostPSO = cm.hostPSO
							gp.isDXIL = true
						}
					}
					if gp.hostPSO != 0 {
						ls.hostMeshPSO = gp.hostPSO
					}
				}
				if ls.hostMeshPSO != 0 && len(st.listDraws[this]) < 4096 {
					pass := gpu.HostDrawPass{
						IsMesh:         true,
						IsDepthOnly:    ls.rtvCount == 0 && ls.rtvVA == 0 && ls.meshGuestPSO != nil && !ls.meshGuestPSO.hasPS,
						MeshX:          gx,
						MeshY:          gy,
						MeshZ:          gz,
						IndirectArgVA:  argAddr,
						HasDSV:         ls.hasDSV,
				DSVGuestVA:     ls.dsvVA,
						HostPSO:        ls.hostMeshPSO,
						IsDXIL:         true,
						TargetVA:       ls.rtvVA,
						TargetW:        ls.rtvW,
						TargetH:        ls.rtvH,
						ExtraTargetVAs: ls.extraRTVVAs,
						NumTargets:     ls.rtvCount,
						SRVGuestVA:     ls.srvVA,
						UserData:       ls.gfxUserData,
					}
					if ls.rootVA >= 0x10000 {
						cbLen := ls.rootSize
						if cbLen < 1024 {
							cbLen = 1024
						}
						if cbLen > 16384 {
							cbLen = 16384
						}
						if avail := guestReadableLen(ls.rootVA, uint64(cbLen)); avail > 0 {
							pass.CBData = make([]byte, avail)
							copy(pass.CBData, unsafe.Slice((*byte)(osPtr(ls.rootVA)), avail))
						}
					}
					st.listDraws[this] = append(st.listDraws[this], pass)
					if os.Getenv("ASTRAL_3D_SCREENSHOT") == "1" && ls.rtvVA != 0 && ls.meshGuestPSO != nil && ls.meshGuestPSO.hasPS && meshDumpOnce.CompareAndSwap(false, true) {
						msRaw := st.dxbcBlobs[ls.meshGuestPSO.msHash]
						psRaw := st.dxbcBlobs[ls.meshGuestPSO.psHash]
						if len(msRaw) > 0 {
							_ = os.WriteFile(os.TempDir()+"\\astral_first_ms.dxbc", msRaw, 0o644)
						}
						if len(psRaw) > 0 {
							_ = os.WriteFile(os.TempDir()+"\\astral_first_ps.dxbc", psRaw, 0o644)
						}
						slog.Info("ASTRAL_FIRST_MESH_DUMP",
							"gx", gx, "gy", gy, "gz", gz,
							"tgt", fmt.Sprintf("0x%X", ls.rtvVA),
							"msLen", len(msRaw), "psLen", len(psRaw),
							"ud", fmt.Sprintf("%08X %08X %08X %08X %08X %08X %08X %08X",
								ls.gfxUserData[0], ls.gfxUserData[1], ls.gfxUserData[2], ls.gfxUserData[3],
								ls.gfxUserData[4], ls.gfxUserData[5], ls.gfxUserData[6], ls.gfxUserData[7]))
					}
				}
				st.mu.Unlock()
				if indirectMeshOnce.CompareAndSwap(false, true) {
					slog.Info("ID3D12GraphicsCommandListX!ExecuteIndirect actif (GPU-driven)", "kind", "DISPATCH_MESH", "count", cnt, "x", gx, "y", gy, "z", gz, "argVA", fmt.Sprintf("0x%X", argAddr))
				}
			} else { // DRAW_INDEXED (20 octets)
				idxCount := *(*uint32)(osPtr(ea + 0))
				instCount := *(*uint32)(osPtr(ea + 4))
				startIdx := *(*uint32)(osPtr(ea + 8))
				baseVtx := *(*int32)(osPtr(ea + 12))
				startInst := *(*uint32)(osPtr(ea + 16))
				if idxCount > 0 && idxCount <= 10_000_000 && instCount > 0 && instCount <= 100_000 {
					st.drawCalls.Add(1)
					recordDrawPass(this, true, idxCount, instCount, startIdx, baseVtx, startInst)
					if indirectDrawOnce.CompareAndSwap(false, true) {
						slog.Info("ID3D12GraphicsCommandListX!ExecuteIndirect actif", "kind", "DRAW_INDEXED", "count", cnt, "idx", idxCount, "inst", instCount)
					}
				}
			}
		}
		return 0
	})
	cbListSetDescriptorHeaps := syscall.NewCallback(func(this, numHeapsArg, heapsPtr uintptr) uintptr {
		listSlotHits[32].Add(1)
		n := uint32(numHeapsArg)
		if n == 0 || n > 4 || heapsPtr < 0x10000 || heapsPtr >= 0x800000000000 || !isGuestReadable(heapsPtr, uint64(n)*8) {
			return 0
		}
		heaps := unsafe.Slice((*uintptr)(osPtr(heapsPtr)), n)
		st.mu.Lock()
		for _, hObj := range heaps {
			if hi, ok := st.heapInfos[hObj]; ok && hi.heapType == 0 && hi.baseAddr >= 0x10000 && hi.numDescs > 0 {
				st.activeBindlessHeapBase = hi.baseAddr
				st.activeBindlessHeapCount = hi.numDescs
				if hi.numDescs > st.primaryBindlessCount {
					st.primaryBindlessBase = hi.baseAddr
					st.primaryBindlessCount = hi.numDescs
				}
			}
		}
		st.mu.Unlock()
		return 0
	})
	cmdListSlots[10] = cbListReset               // Reset
	cmdListSlots[12] = cbListDrawInst            // DrawInstanced
	cmdListSlots[13] = cbListDrawIdx             // DrawIndexedInstanced
	cmdListSlots[14] = cbListDispatch            // Dispatch
	cmdListSlots[15] = cbListCopyBufRegion       // CopyBufferRegion
	cmdListSlots[16] = cbListCopyTexRegion       // CopyTextureRegion
	cmdListSlots[17] = cbListCopyResource        // CopyResource
	cmdListSlots[20] = cbListSetTopo             // IASetPrimitiveTopology
	cmdListSlots[25] = cbListSetPSO              // SetPipelineState
	cmdListSlots[32] = cbListSetDescriptorHeaps  // SetDescriptorHeaps (Xbox #32 = PC #28)
	cmdListSlots[33] = cbListSetCSRootSig        // SetComputeRootSignature (Xbox #33 = PC #29)
	cmdListSlots[34] = cbListSetGfxRootSig       // SetGraphicsRootSignature (Xbox #34 = PC #30)
	cmdListSlots[35] = cbListSetComputeRootTable // SetComputeRootDescriptorTable (Xbox #35 = PC #31)
	cmdListSlots[36] = cbListSetRootTable        // SetGraphicsRootDescriptorTable (Xbox #36 = PC #32)
	cmdListSlots[37] = cbListSetCSRootConst      // SetComputeRoot32BitConstant (Xbox #37)
	cmdListSlots[38] = cbListSetGfxRootConst     // SetGraphicsRoot32BitConstant (Xbox #38)
	cmdListSlots[39] = cbListSetCSRootConsts     // SetComputeRoot32BitConstants (Xbox #39)
	cmdListSlots[40] = cbListSetGfxRootConsts    // SetGraphicsRoot32BitConstants (Xbox #40)
	cmdListSlots[41] = cbListSetComputeRootCBV   // SetComputeRootConstantBufferView (Xbox #41 = PC #37)
	cmdListSlots[42] = cbListSetRootCBV          // SetGraphicsRootConstantBufferView (Xbox #42 = PC #38)
	cmdListSlots[43] = cbListSetComputeRootSRV   // SetComputeRootShaderResourceView (Xbox #43 = PC #39)
	cmdListSlots[44] = cbListSetRootSRV          // SetGraphicsRootShaderResourceView (Xbox #44 = PC #40)
	cmdListSlots[45] = cbListSetComputeRootUAV   // SetComputeRootUnorderedAccessView (Xbox #45 = PC #41)
	cmdListSlots[46] = cbListSetRootUAV          // SetGraphicsRootUnorderedAccessView (Xbox #46 = PC #42)
	cmdListSlots[47] = cbListSetIB               // IASetIndexBuffer (Xbox #47 = PC #43)
	cmdListSlots[48] = cbListSetVB               // IASetVertexBuffers (Xbox #48 = PC #44)
	cmdListSlots[50] = cbListSetRTVs             // OMSetRenderTargets (Xbox #50 = PC #46)
	cmdListSlots[51] = cbListClearDSV            // ClearDepthStencilView (Xbox #51 = PC #47)
	cmdListSlots[52] = cbListClearRTV            // ClearRenderTargetView (Xbox slot 52 = PC slot 48)
	cmdListSlots[60] = cbListCopyMem             // CopyMemoryToMemoryX (2020, 0x1E0)
	cmdListSlots[61] = cbListExecuteIndirect     // ExecuteIndirect (2026 +2, 0x1E8)
	cmdListSlots[62] = cbListCopyMem             // CopyMemoryToMemoryX (2026 +2, 0x1F0)
	cmdListSlots[71] = cbListWrite32             // WriteValueBottomOfPipe 32-bit (2026 +2, 0x238)
	cmdListSlots[72] = cbListWrite64             // WriteValueBottomOfPipe 64-bit / Timestamp (2026 +2, 0x240)
	cmdListSlots[78] = cbListDispatch            // DispatchX (2020, 0x270)
	cmdListSlots[80] = cbListDispatch            // DispatchX (2026 +2, 0x280)
	cmdListSlots[81] = cbListDrawIdxX            // DrawIndexedX (0x288)
	cmdListSlots[85] = cbListCopyTexRegion       // CopyTextureRegionX (2026 +2, 0x2A8)
	cmdListSlots[86] = cbListCopyResource        // CopyResourceX (2026 +2, 0x2B0)
	cmdListSlots[139] = cbListResetX             // ResetX (2026 +2, 0x458)
	var dispatchMeshOnce atomic.Bool
	cbListDispatchMesh := syscall.NewCallback(func(this, x, y, z uintptr) uintptr {
		if uiOnlyFast {
			return 0
		}
		listSlotHits[129].Add(1)
		st.drawCalls.Add(1)
		gx, gy, gz := uint32(x), uint32(y), uint32(z)
		if dispatchMeshOnce.CompareAndSwap(false, true) {
			slog.Info("ID3D12GraphicsCommandListX!DispatchMesh (#129) actif", "x", gx, "y", gy, "z", gz)
		}
		if gx > 0 && gy > 0 && gz > 0 {
			st.mu.Lock()
			ls := st.getListStateLocked(this)
			if ls.hostMeshPSO == 0 && ls.meshGuestPSO != nil && ls.meshGuestPSO.hasMS {
				gp := ls.meshGuestPSO
				if gp.hostPSO == 0 {
					var mk [32]byte
					copy(mk[0:16], gp.msHash[:])
					if gp.hasPS {
						copy(mk[16:32], gp.psHash[:])
					}
					if cm, ok := st.meshPSOCache[mk]; ok && cm.hostPSO != 0 {
						gp.hostPSO = cm.hostPSO
						gp.isDXIL = true
					}
				}
				if gp.hostPSO != 0 {
					ls.hostMeshPSO = gp.hostPSO
				}
			}
			if ls.hostMeshPSO != 0 && len(st.listDraws[this]) < 2048 {
				pass := gpu.HostDrawPass{
					IsMesh:         true,
					IsDepthOnly:    ls.rtvCount == 0 && ls.rtvVA == 0 && ls.meshGuestPSO != nil && !ls.meshGuestPSO.hasPS,
					MeshX:          gx,
					MeshY:          gy,
					MeshZ:          gz,
					HasDSV:         ls.hasDSV,
				DSVGuestVA:     ls.dsvVA,
					HostPSO:        ls.hostMeshPSO,
					IsDXIL:         true,
					TargetVA:       ls.rtvVA,
					TargetW:        ls.rtvW,
					TargetH:        ls.rtvH,
					ExtraTargetVAs: ls.extraRTVVAs,
					NumTargets:     ls.rtvCount,
					SRVGuestVA:     ls.srvVA,
					UserData:       ls.gfxUserData,
				}
				if ls.rootVA >= 0x10000 {
					cbLen := ls.rootSize
					if cbLen < 1024 {
						cbLen = 1024
					}
					if cbLen > 16384 {
						cbLen = 16384
					}
					if avail := guestReadableLen(ls.rootVA, uint64(cbLen)); avail > 0 {
						pass.CBData = make([]byte, avail)
						copy(pass.CBData, unsafe.Slice((*byte)(osPtr(ls.rootVA)), avail))
					}
				}
				st.listDraws[this] = append(st.listDraws[this], pass)
			}
			st.mu.Unlock()
		}
		return 0
	})
	cmdListSlots[129] = cbListDispatchMesh // DispatchMesh (2026 +2, 0x408)
	cmdListSlots[148] = cbListAllocUpload  // AllocateUploadMemory (0x4A0)
	cmdListProto := NewCOMObjectWithHeader("ID3D12GraphicsCommandListX", 160, 0x1000, cmdListSlots)
	cmdListVtable := *(*uintptr)(osPtr(cmdListProto))

	newCommandList := func() uintptr {
		st.listsCreated.Add(1)
		mem, _, _ := k32VirtualAlloc.Call(0, 0x1000, 0x3000, 0x04 /* PAGE_READWRITE */)
		if mem != 0 {
			*(*uintptr)(osPtr(mem)) = cmdListVtable
		}
		return mem
	}

	// Vtable partagée pour ID3D12FenceX : valeur 64-bit en mémoire directe à this+0x10 (slot 12 = GetAddress)
	fenceProto := NewCOMObjectWithHeader("ID3D12FenceX", 16, 0x20, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK, 7: cbGetDevice,
		8: syscall.NewCallback(func(this uintptr) uintptr { // GetCompletedValue
			if this == 0 {
				return 0
			}
			return uintptr(atomic.LoadUint64((*uint64)(osPtr(this + 0x10))))
		}),
		9: syscall.NewCallback(func(this, val, ev uintptr) uintptr { // SetEventOnCompletion
			if this == 0 {
				return hresultInvalidArg
			}
			// Vérifie et enregistre le waiter sous st.mu pour éliminer la course lost-wakeup avec signalFence.
			st.mu.Lock()
			cur := atomic.LoadUint64((*uint64)(osPtr(this + 0x10)))
			if cur >= uint64(val) {
				st.mu.Unlock()
				if ev != 0 {
					_, _, _ = k32SetEvent.Call(ev)
				}
				return hresultOK
			}
			if ev != 0 {
				st.fenceWaiters[this] = append(st.fenceWaiters[this], fenceWaiter{val: uint64(val), event: ev})
				st.mu.Unlock()
				return hresultOK
			}
			st.mu.Unlock()
			// ev == NULL : attente synchrone D3D12 jusqu'à ce que le fence atteigne val
			for atomic.LoadUint64((*uint64)(osPtr(this+0x10))) < uint64(val) {
				runtime.Gosched()
			}
			return hresultOK
		}),
		10: syscall.NewCallback(func(this, v uintptr) uintptr { // Signal
			signalFence(this, uint64(v))
			return hresultOK
		}),
		11: cbOK, // GetCreationFlags
		12: syscall.NewCallback(func(this uintptr) uintptr { // GetGPUVirtualAddress / GetAddress (0x60)
			if this == 0 {
				return 0
			}
			return this + 0x10
		}),
	})
	fenceVtable := *(*uintptr)(osPtr(fenceProto))

	newFence := func(initVal uint64) uintptr {
		st.fencesCreated.Add(1)
		mem, _, _ := k32VirtualAlloc.Call(0, 0x40, 0x3000, 0x04)
		if mem != 0 {
			*(*uintptr)(osPtr(mem)) = fenceVtable
			atomic.StoreUint64((*uint64)(osPtr(mem+0x10)), initVal)
		}
		return mem
	}

	// Vtable partagée pour ID3D12DescriptorHeapX
	descHeapProto := NewCOMObject("ID3D12DescriptorHeapX", 16, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK, 7: cbGetDevice,
		// Xbox ABI : slots 9 et 10 retournent le handle 8 octets directement dans RAX !
		9: syscall.NewCallback(func(this uintptr) uintptr { // GetCPUDescriptorHandleForHeapStart
			st.mu.Lock()
			b := st.heapBases[this]
			st.mu.Unlock()
			return uintptr(b)
		}),
		10: syscall.NewCallback(func(this uintptr) uintptr { // GetGPUDescriptorHandleForHeapStart
			st.mu.Lock()
			b := st.heapBases[this]
			st.mu.Unlock()
			return uintptr(b)
		}),
	})
	descHeapVtable := *(*uintptr)(osPtr(descHeapProto))

	newDescriptorHeap := func(descPtr uintptr) uintptr {
		st.heapsCreated.Add(1)
		// D3D12_DESCRIPTOR_HEAP_DESC : { Type u32, NumDescriptors u32, Flags u32, NodeMask u32 }
		// Suivi sur Xbox Series (GTA VI) d'un Placement optionnel { Address u64 (+16), Size u64 (+24) }.
		var baseAddr uintptr
		numDescs := uintptr(4096)
		stride := uintptr(128)
		var heapType uint32
		var shaderVisible bool
		var placementAddr uint64
		if descPtr != 0 {
			heapType = *(*uint32)(osPtr(descPtr))
			n := *(*uint32)(osPtr(descPtr + 4))
			flags := *(*uint32)(osPtr(descPtr + 8))
			shaderVisible = (flags & 1) != 0
			if isGuestReadable(descPtr+16, 8) {
				placementAddr = *(*uint64)(osPtr(descPtr + 16))
			}
			if n > 0 {
				if n > 524288 {
					numDescs = 524288
				} else {
					numDescs = uintptr(n)
				}
			}
			switch heapType {
			case 0:
				stride = 32
			case 1:
				stride = 16
			default:
				stride = 128
			}
		}
		bytes := numDescs * stride
		if bytes < 65536 {
			bytes = 65536
		}
		if placementAddr >= 0x10000 && placementAddr < 0x800000000000 && isGuestReadable(uintptr(placementAddr), uint64(bytes)) {
			baseAddr = uintptr(placementAddr)
		}
		if baseAddr == 0 {
			if heapType == 0 {
				// Aligne le heap CBV_SRV_UAV sur 32 MiB (0x2000000) afin que ((heapBase + slot*32) >> 5) & 0xFFFFF == slot
				// pour TOUS les accès SM 6.6 ResourceDescriptorHeap[idx] dans les shaders DXIL !
				const align32M = uintptr(32 << 20)
				raw, _, _ := k32VirtualAlloc.Call(0, bytes+align32M, 0x3000 /* COMMIT|RESERVE */, 0x04 /* PAGE_READWRITE */)
				if raw != 0 {
					baseAddr = (raw + align32M - 1) &^ (align32M - 1)
				}
			} else {
				baseAddr, _, _ = k32VirtualAlloc.Call(0, bytes, 0x3000 /* COMMIT|RESERVE */, 0x04 /* PAGE_READWRITE */)
			}
			if baseAddr == 0 {
				baseAddr = uintptr(st.nextHeapBase.Add(0x2000000))
			}
		}
		obj, _, _ := k32VirtualAlloc.Call(0, 0x20, 0x3000, 0x04)
		if obj != 0 {
			*(*uintptr)(osPtr(obj)) = descHeapVtable
			st.mu.Lock()
			st.heapBases[obj] = uint64(baseAddr)
			st.heapInfos[obj] = guestHeapInfo{
				baseAddr:      baseAddr,
				heapType:      heapType,
				numDescs:      uint32(numDescs),
				shaderVisible: shaderVisible,
			}
			if heapType == 0 && shaderVisible && numDescs >= 1024 {
				if st.activeBindlessHeapBase == 0 {
					st.activeBindlessHeapBase = baseAddr
					st.activeBindlessHeapCount = uint32(numDescs)
				}
				if uint32(numDescs) > st.primaryBindlessCount {
					st.primaryBindlessBase = baseAddr
					st.primaryBindlessCount = uint32(numDescs)
				}
			}
			st.mu.Unlock()
		}
		return obj
	}

	// Vtable partagée pour ID3D12ResourceX (0 callback alloué par ressource)
	resProto := NewCOMObject("ID3D12ResourceX", 24, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK, 7: cbGetDevice,
		8: syscall.NewCallback(func(this, subres, readRange, outDataPtr uintptr) uintptr { // Map
			st.mu.Lock()
			va := st.resGPUAddrs[this]
			st.mu.Unlock()
			if outDataPtr != 0 {
				*(*uintptr)(osPtr(outDataPtr)) = uintptr(va)
			}
			return hresultOK
		}),
		9: cbOK, // Unmap
		10: syscall.NewCallback(func(a0, a1 uintptr) uintptr { // GetDesc (struct return 56 bytes)
			st.mu.Lock()
			_, isA0 := st.resGPUAddrs[a0]
			var thisObj, outPtr uintptr
			if isA0 {
				thisObj, outPtr = a0, a1
			} else {
				thisObj, outPtr = a1, a0
			}
			d := st.resDescs[thisObj]
			st.mu.Unlock()
			if outPtr >= 0x10000 {
				*(*xgResourceDesc)(osPtr(outPtr)) = d
			}
			return outPtr
		}),
		11: syscall.NewCallback(func(this uintptr) uintptr { // GetGPUVirtualAddress
			st.mu.Lock()
			va := st.resGPUAddrs[this]
			st.mu.Unlock()
			return uintptr(va)
		}),
	})
	resVtable := *(*uintptr)(osPtr(resProto))

	newResource := func(gpuVA uint64, descPtr uintptr) uintptr {
		st.resCreated.Add(1)
		// D3D12_RESOURCE_DESC : { Dimension u32 (+0), Alignment u64 (+8), Width u64 (+16), Height u32 (+24), ... }
		var desc xgResourceDesc
		allocBytes := uintptr(4 << 20) // 4 MiB par défaut
		if descPtr != 0 {
			desc = *(*xgResourceDesc)(osPtr(descPtr))
			if desc.Dimension == 1 && desc.Width > 0 && desc.Width <= (512<<20) { // BUFFER
				allocBytes = uintptr((desc.Width + 4095) &^ 4095)
			} else if desc.Dimension == 3 && desc.Width > 0 && desc.Height > 0 { // TEXTURE2D
				s := desc.Width * uint64(desc.Height) * 4
				if s < 65536 {
					s = 65536
				}
				s = (s + 65535) &^ 65535
				if s <= (512 << 20) {
					allocBytes = uintptr(s)
				}
			}
		}
		if gpuVA == 0 {
			var mem uintptr
			if kbaseVirtAlloc2.Find() == nil {
				hProc, _, _ := k32GetCurrProc.Call()
				req := memAddressRequirements{
					LowestStartingAddress: 1 << 32,
					HighestEndingAddress:  (uintptr(1) << 40) - 1,
				}
				param := memExtendedParameter{
					Type:    1,
					Pointer: uintptr(unsafe.Pointer(&req)),
				}
				mem, _, _ = kbaseVirtAlloc2.Call(hProc, 0, allocBytes, 0x3000, 0x04, uintptr(unsafe.Pointer(&param)), 1)
			}
			if mem == 0 {
				mem, _, _ = k32VirtualAlloc.Call(0, allocBytes, 0x3000 /* COMMIT|RESERVE */, 0x04 /* PAGE_READWRITE */)
			}
			if mem != 0 {
				gpuVA = uint64(mem)
			} else {
				gpuVA = st.nextGPUAddr.Add(0x100000)
			}
		}
		obj, _, _ := k32VirtualAlloc.Call(0, 0x20, 0x3000, 0x04)
		if obj != 0 {
			*(*uintptr)(osPtr(obj)) = resVtable
			st.mu.Lock()
			st.resGPUAddrs[obj] = gpuVA
			st.resDescs[obj] = desc
			st.mu.Unlock()
			if desc.Dimension == 1 && desc.Width > 0 && gpuVA >= 0x10000 {
				gpu.RegisterHostGPUBuffer(gpuVA, desc.Width)
			}
		}
		return obj
	}

	genericChildProto := NewCOMObject("ID3D12DeviceChildX", 24, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK, 7: cbGetDevice,
	})
	genericChildVtable := *(*uintptr)(osPtr(genericChildProto))
	newGenericChild := func(area string) uintptr {
		obj, _, _ := k32VirtualAlloc.Call(0, 0x20, 0x3000, 0x04)
		if obj != 0 {
			*(*uintptr)(osPtr(obj)) = genericChildVtable
		}
		return obj
	}

	psoProto := NewCOMObjectWithHeader("ID3D12PipelineStateX", 16, 0x40, map[int]uintptr{
		3: cbOK, 4: cbOK, 5: cbOK, 6: cbOK, 7: cbGetDevice,
		8: cbOK, // GetCachedBlob
	})
	psoVtable := *(*uintptr)(osPtr(psoProto))
	newPipelineState := func() uintptr {
		st.psoCreated.Add(1)
		// En-tête 0x40 octets mis à zéro (16 octets Object + 32 octets paquet inline Xbox)
		obj, _, _ := k32VirtualAlloc.Call(0, 0x40, 0x3000, 0x04)
		if obj != 0 {
			*(*uintptr)(osPtr(obj)) = psoVtable
		}
		return obj
	}

	// --- Callbacks des slots ID3D12DeviceX ---
	cbCreateQueue := syscall.NewCallback(func(this, desc, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateCommandQueue", "iid", FormatGUID(iid))
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newQueue()
		}
		return hresultOK
	})
	cbCreateAllocator := syscall.NewCallback(func(this, listType, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateCommandAllocator", "type", listType)
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newAllocator()
		}
		return hresultOK
	})
	var psoTraceCount atomic.Int64
	inspectPSO := func(kind string, desc uintptr) {
		if !gpuTrace || desc < 0x10000 {
			return
		}
		n := psoTraceCount.Add(1)
		if n > 8 {
			return
		}
		rootSig := *(*uintptr)(osPtr(desc + 0x00))
		vsPtr := *(*uintptr)(osPtr(desc + 0x08))
		vsLen := *(*uint64)(osPtr(desc + 0x10))
		psPtr := *(*uintptr)(osPtr(desc + 0x18))
		psLen := *(*uint64)(osPtr(desc + 0x20))
		magicStr := func(p uintptr, l uint64) string {
			if p < 0x10000 || l < 4 {
				return "-"
			}
			b := unsafe.Slice((*byte)(osPtr(p)), 4)
			return fmt.Sprintf("%q(%02X%02X%02X%02X)", string(b), b[0], b[1], b[2], b[3])
		}
		slog.Info("GPU_TRACE "+kind, "n", n, "rootSig", fmt.Sprintf("0x%X", rootSig),
			"vsLen", vsLen, "vsMagic", magicStr(vsPtr, vsLen),
			"psLen", psLen, "psMagic", magicStr(psPtr, psLen))
	}
	var dxbcRejectLogs atomic.Int32
	storeDXBCBlob := func(p uintptr, l uint64) ([16]byte, bool) {
		var h [16]byte
		if p < 0x10000 || p >= 0x800000000000 || l < 32 || l > (16<<20) || !isGuestReadable(p, l) {
			if p != 0 && l != 0 && dxbcRejectLogs.Add(1) <= 10 {
				slog.Warn("storeDXBCBlob: plage invalide", "ptr", fmt.Sprintf("0x%X", p), "len", l)
			}
			return h, false
		}
		src := unsafe.Slice((*byte)(osPtr(p)), l)
		if src[0] != 'D' || src[1] != 'X' || src[2] != 'B' || src[3] != 'C' {
			if dxbcRejectLogs.Add(1) <= 10 {
				slog.Warn("storeDXBCBlob: magic non-DXBC", "ptr", fmt.Sprintf("0x%X", p), "len", l,
					"magic", fmt.Sprintf("%02X%02X%02X%02X", src[0], src[1], src[2], src[3]))
			}
			return h, false
		}
		copy(h[:], src[4:20])
		st.mu.Lock()
		if _, exists := st.dxbcBlobs[h]; !exists {
			cp := make([]byte, l)
			copy(cp, src)
			st.dxbcBlobs[h] = cp
		}
		st.mu.Unlock()
		return h, true
	}
	parseRT0Blend := func(blendDescPtr uintptr) *gpu.HostBlendState {
		rt0 := blendDescPtr + 8
		en := *(*int32)(osPtr(rt0 + 0))
		logicEn := *(*int32)(osPtr(rt0 + 4))
		src := *(*uint32)(osPtr(rt0 + 8))
		dst := *(*uint32)(osPtr(rt0 + 12))
		op := *(*uint32)(osPtr(rt0 + 16))
		srcA := *(*uint32)(osPtr(rt0 + 20))
		dstA := *(*uint32)(osPtr(rt0 + 24))
		opA := *(*uint32)(osPtr(rt0 + 28))
		mask := *(*uint8)(osPtr(rt0 + 36))
		if (en != 0 && en != 1) || (logicEn != 0 && logicEn != 1) {
			return nil
		}
		if src < 1 || src > 19 || dst < 1 || dst > 19 || op < 1 || op > 5 ||
			srcA < 1 || srcA > 19 || dstA < 1 || dstA > 19 || opA < 1 || opA > 5 {
			return nil
		}
		if mask == 0 {
			mask = 0x0F
		}
		return &gpu.HostBlendState{
			BlendEnable:    en != 0,
			SrcBlend:       src,
			DestBlend:      dst,
			BlendOp:        op,
			SrcBlendAlpha:  srcA,
			DestBlendAlpha: dstA,
			BlendOpAlpha:   opA,
			WriteMask:      mask,
		}
	}
	parseInputLayout := func(elemsPtr uintptr, num uint32) []gpu.HostInputElement {
		if elemsPtr < 0x10000 || elemsPtr >= 0x800000000000 || num == 0 || num > 16 {
			return nil
		}
		if !isGuestReadable(elemsPtr, uint64(num)*32) {
			return nil
		}
		out := make([]gpu.HostInputElement, 0, num)
		for i := uint32(0); i < num; i++ {
			e := elemsPtr + uintptr(i)*32
			namePtr := *(*uintptr)(osPtr(e + 0))
			if namePtr < 0x10000 || namePtr >= 0x800000000000 || !isGuestReadable(namePtr, 1) {
				return nil
			}
			var nb []byte
			for k := uintptr(0); k < 64; k++ {
				ch := *(*byte)(osPtr(namePtr + k))
				if ch == 0 {
					break
				}
				if ch < 0x20 || ch > 0x7E {
					return nil
				}
				nb = append(nb, ch)
			}
			if len(nb) == 0 {
				return nil
			}
			semIdx := *(*uint32)(osPtr(e + 8))
			fmtID := *(*uint32)(osPtr(e + 12))
			slot := *(*uint32)(osPtr(e + 16))
			off := *(*uint32)(osPtr(e + 20))
			if fmtID == 0 || fmtID > 132 || slot > 15 {
				return nil
			}
			out = append(out, gpu.HostInputElement{
				SemanticName:      string(nb),
				SemanticIndex:     semIdx,
				Format:            fmtID,
				InputSlot:         slot,
				AlignedByteOffset: off,
				HasOffset:         true,
			})
		}
		return out
	}
	storeGraphicsPSODesc := func(psoObj, desc uintptr) {
		if desc < 0x10000 {
			return
		}
		vsPtr := *(*uintptr)(osPtr(desc + 0x08))
		vsLen := *(*uint64)(osPtr(desc + 0x10))
		psPtr := *(*uintptr)(osPtr(desc + 0x18))
		psLen := *(*uint64)(osPtr(desc + 0x20))
		ilPtr := *(*uintptr)(osPtr(desc + 0x220))
		ilNum := *(*uint32)(osPtr(desc + 0x228))
		gp := &guestPSO{
			blend:      parseRT0Blend(desc + 0x78),
			inputElems: parseInputLayout(ilPtr, ilNum),
		}
		if h, ok := storeDXBCBlob(vsPtr, vsLen); ok {
			gp.vsHash, gp.hasVS = h, true
		}
		if h, ok := storeDXBCBlob(psPtr, psLen); ok {
			gp.psHash, gp.hasPS = h, true
		}
		if gp.hasVS || gp.hasPS {
			st.gfxPSOCreated.Add(1)
			st.mu.Lock()
			if gp.hasVS {
				st.uniqueVS[gp.vsHash] = struct{}{}
			}
			if gp.hasPS {
				st.uniquePS[gp.psHash] = struct{}{}
			}
			st.psos[psoObj] = gp
			st.mu.Unlock()
		}
	}
	storeComputePSODesc := func(psoObj, desc uintptr) {
		if desc < 0x10000 {
			return
		}
		csPtr := *(*uintptr)(osPtr(desc + 0x08))
		csLen := *(*uint64)(osPtr(desc + 0x10))
		if h, ok := storeDXBCBlob(csPtr, csLen); ok {
			st.csPSOCreated.Add(1)
			st.mu.Lock()
			st.uniqueCS[h] = struct{}{}
			st.psos[psoObj] = &guestPSO{csHash: h, hasCS: true}
			st.mu.Unlock()
		}
	}
	cbCreatePSO := syscall.NewCallback(func(this, desc, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateGraphicsPSO")
		psoObj := newPipelineState()
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = psoObj
		}
		storeGraphicsPSODesc(psoObj, desc)
		inspectPSO("CreatePSO", desc)
		return hresultOK
	})
	cbCreateComputePSO := syscall.NewCallback(func(this, desc, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateComputePSO")
		psoObj := newPipelineState()
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = psoObj
		}
		storeComputePSODesc(psoObj, desc)
		return hresultOK
	})
	// Tailles exactes des sous-objets D3D12_PIPELINE_STATE_SUBOBJECT_TYPE sur Xbox Series
	// (AS = 23, MS = 24 sur console ; vérifié par VIctory pipeline.rs).
	subobjectSize := func(kind uint32) (uint64, bool) {
		switch kind {
		case 1, 2, 3, 4, 5, 6, 12, 19, 23, 24:
			return 24, true
		case 0, 17:
			return 16, true
		case 7, 15:
			return 40, true
		case 8:
			return 336, true
		case 10:
			return 48, true
		case 11:
			return 56, true
		case 21:
			return 64, true
		case 22:
			return 32, true
		case 9, 13, 14, 16, 18, 20:
			return 8, true
		default:
			return 0, false
		}
	}
	var unknownSubLogs atomic.Int32
	var noVSLogs atomic.Int32
	cbCreatePSOStream := syscall.NewCallback(func(this, streamDesc, iid, outPtr uintptr) uintptr {
		inCreatePSO.Store(true)
		defer inCreatePSO.Store(false)
		psoObj := newPipelineState()
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = psoObj
		}
		if streamDesc >= 0x10000 {
			sz := *(*uint64)(osPtr(streamDesc + 0))
			sub := *(*uintptr)(osPtr(streamDesc + 8))
			if sub >= 0x10000 && sz >= 8 && sz <= 16384 && isGuestReadable(sub, sz) {
				gp := &guestPSO{}
				for at := uint64(0); at+8 <= sz; {
					kind := *(*uint32)(osPtr(sub + uintptr(at)))
					step, ok := subobjectSize(kind)
					if !ok || at+step > sz {
						if !ok && unknownSubLogs.Add(1) <= 12 {
							slog.Warn("CreatePSOStream: sous-objet inconnu", "kind", kind, "at", at, "sz", sz, "pso", fmt.Sprintf("0x%X", psoObj))
						}
						// Sous-objet Xbox Series inconnu (kind >= 25) : on avance par pas de 8 octets
						// en continuant de scanner les bytecodes DXBC (VS/PS/CS/AS/MS) au lieu d'abandonner !
						at += 8
						continue
					}
					switch kind {
					case 1, 2, 6, 23, 24: // VS, PS, CS, AS(23), MS(24) : bytecode à +8 (ptr u64, len u64)
						ptrVal := *(*uint64)(osPtr(sub + uintptr(at+8)))
						lenVal := *(*uint64)(osPtr(sub + uintptr(at+16)))
						if ptrVal >= 0x10000 && ptrVal < 0x800000000000 && lenVal >= 32 && lenVal <= (16<<20) {
							if h, okB := storeDXBCBlob(uintptr(ptrVal), lenVal); okB {
								switch kind {
								case 1:
									gp.vsHash, gp.hasVS = h, true
								case 2:
									gp.psHash, gp.hasPS = h, true
								case 6:
									gp.csHash, gp.hasCS = h, true
								case 23:
									gp.asHash, gp.hasAS = h, true
								case 24:
									gp.msHash, gp.hasMS = h, true
								}
							}
						}
					case 8: // BLEND_DESC à +4
						if gp.blend == nil {
							gp.blend = parseRT0Blend(sub + uintptr(at+4))
						}
					case 12: // INPUT_LAYOUT à +8 (ptr u64, numElems u32)
						if len(gp.inputElems) == 0 {
							ilPtr := *(*uintptr)(osPtr(sub + uintptr(at+8)))
							ilNum := *(*uint32)(osPtr(sub + uintptr(at+16)))
							gp.inputElems = parseInputLayout(ilPtr, ilNum)
						}
					}
					at += step
				}
				if gp.hasPS && !gp.hasVS && !gp.hasMS && noVSLogs.Add(1) <= 10 {
					slog.Warn("CreatePSOStream: PS sans VS/MS", "pso", fmt.Sprintf("0x%X", psoObj), "sz", sz, "hasAS", gp.hasAS, "hasCS", gp.hasCS)
				}
				if gp.hasVS || gp.hasPS || gp.hasCS || gp.hasMS || gp.hasAS {
					switch {
					case gp.hasMS:
						st.meshPSOCreated.Add(1)
					case gp.hasCS && !gp.hasVS:
						st.csPSOCreated.Add(1)
					default:
						st.gfxPSOCreated.Add(1)
					}
					st.mu.Lock()
					if gp.hasVS {
						st.uniqueVS[gp.vsHash] = struct{}{}
					}
					if gp.hasPS {
						st.uniquePS[gp.psHash] = struct{}{}
					}
					if gp.hasMS {
						st.uniqueMS[gp.msHash] = struct{}{}
					}
					if gp.hasCS {
						st.uniqueCS[gp.csHash] = struct{}{}
					}
					st.psos[psoObj] = gp
					st.mu.Unlock()
				}
			}
		}
		return hresultOK
	})
	cbDeserializePSOX := syscall.NewCallback(func(this, state, iid, outPtr uintptr) uintptr {
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = 0
		}
		return hresultNotImpl
	})
	cbSerializePSOX := syscall.NewCallback(func(this, pso uintptr) uintptr {
		return 0x80070005 // E_ACCESSDENIED
	})
	cbCreateDerivedPSOX := syscall.NewCallback(func(this, base, count, patches, iid, outPtr uintptr) uintptr {
		psoObj := newPipelineState()
		if base != 0 {
			st.mu.Lock()
			if bp, ok := st.psos[base]; ok && bp != nil {
				derived := &guestPSO{
					vsHash: bp.vsHash, psHash: bp.psHash, csHash: bp.csHash,
					asHash: bp.asHash, msHash: bp.msHash,
					hasVS: bp.hasVS, hasPS: bp.hasPS, hasCS: bp.hasCS,
					hasAS: bp.hasAS, hasMS: bp.hasMS,
					isDXIL:     bp.isDXIL,
					blend:      bp.blend,
					inputElems: bp.inputElems,
					vsCBSlot:   bp.vsCBSlot,
					psCBSlot:   bp.psCBSlot,
					psSRVSlots: bp.psSRVSlots,
					psSRVCount: bp.psSRVCount,
					hostPSO:    bp.hostPSO,
				}
				if derived.hostPSO != 0 {
					derived.compiled.Store(true)
				}
				st.psos[psoObj] = derived
			}
			st.mu.Unlock()
		}
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = psoObj
		}
		return hresultOK
	})
	cbCreateGraphicsPSOX := syscall.NewCallback(func(this, desc, extensions, extended, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateGraphicsPipelineStateX", "ext", extensions)
		psoObj := newPipelineState()
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = psoObj
		}
		storeGraphicsPSODesc(psoObj, desc)
		inspectPSO("CreateGraphicsPSOX", desc)
		return hresultOK
	})
	cbCreateComputePSOX := syscall.NewCallback(func(this, desc, extensions, extended, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateComputePipelineStateX", "ext", extensions)
		psoObj := newPipelineState()
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = psoObj
		}
		storeComputePSODesc(psoObj, desc)
		return hresultOK
	})
	cbCreateList := syscall.NewCallback(func(this, nodeMask, listType, alloc, pso, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateCommandList", "type", listType)
		cl := newCommandList()
		if cl != 0 && pso != 0 && bindPSOOnList != nil {
			bindPSOOnList(cl, pso)
		}
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = cl
		}
		return hresultOK
	})
	cbCreateListX := syscall.NewCallback(func(this, nodeMask, listType, flags, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateCommandListX", "type", listType, "flags", flags)
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newCommandList()
		}
		return hresultOK
	})
	cbCreateDescHeap := syscall.NewCallback(func(this, desc, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateDescriptorHeap")
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newDescriptorHeap(desc)
		}
		return hresultOK
	})
	cbDescIncrSize := syscall.NewCallback(func(this, heapType uintptr) uintptr {
		switch uint32(heapType) {
		case 0: // CBV_SRV_UAV
			return 32
		case 1: // SAMPLER
			return 16
		default: // RTV / DSV
			return 128
		}
	})
	cbCreateRootSig := syscall.NewCallback(func(this, nodeMask, blob, blobLen, iid, outPtr uintptr) uintptr {
		if outPtr != 0 {
			obj := newGenericChild("ID3D12RootSignatureX")
			*(*uintptr)(osPtr(outPtr)) = obj
			if blob >= 0x10000 && blobLen >= 32 && blobLen <= (1<<20) && isGuestReadable(blob, uint64(blobLen)) {
				raw := unsafe.Slice((*byte)(osPtr(blob)), blobLen)
				if offs := parseRTS0UserDataOffsets(raw); len(offs) > 0 {
					st.mu.Lock()
					st.rootSigOffsets[obj] = offs
					nRS := len(st.rootSigOffsets)
					st.mu.Unlock()
					if nRS <= 6 {
						slog.Info("ID3D12DeviceX!CreateRootSignature RTS0 parsé",
							"sig", fmt.Sprintf("0x%X", obj), "params", len(offs), "offsets", offs)
					}
				}
			}
		}
		return hresultOK
	})
	cbCustomHeapProps := syscall.NewCallback(func(a0, a1, a2, a3 uintptr) uintptr {
		// Quirk ABI Xbox : struct retournée via pointeur caché (20 octets = 5 u32)
		// On détecte si a0 est le pointeur de retour (a0 != deviceObj) ou a1.
		outPtr := a1
		if a0 != st.deviceObj && a0 != 0 {
			outPtr = a0
		}
		if outPtr != 0 {
			words := unsafe.Slice((*uint32)(osPtr(outPtr)), 5)
			words[0] = 4 // D3D12_HEAP_TYPE_CUSTOM
			words[1] = 2 // CPU_PAGE_PROPERTY_WRITE_COMBINE
			words[2] = 1 // MEMORY_POOL_L0
			words[3] = 1 // CreationNodeMask
			words[4] = 1 // VisibleNodeMask
		}
		return outPtr
	})
	calcDescSize := func(d uintptr) uint64 {
		if d == 0 {
			return 65536
		}
		dim := *(*uint32)(osPtr(d))
		w := *(*uint64)(osPtr(d + 16))
		h := uint64(*(*uint32)(osPtr(d + 24)))
		fmtID := *(*uint32)(osPtr(d + 32))
		if dim == 1 && w > 0 {
			return (w + 65535) &^ 65535
		}
		if w > 0 && h > 0 {
			bpe, block := xgFormatMetrics(fmtID)
			bw := (w + uint64(block) - 1) / uint64(block)
			bh := (h + uint64(block) - 1) / uint64(block)
			s := bw * bh * uint64(bpe)
			if s < 65536 {
				s = 65536
			}
			return (s + 65535) &^ 65535
		}
		return 65536
	}
	cbAllocInfo := syscall.NewCallback(func(a0, a1, a2, a3, a4 uintptr) uintptr {
		outPtr := a1
		descPtr := a4
		if a0 != st.deviceObj && a0 != 0 {
			outPtr = a0
			descPtr = a4
		}
		size := calcDescSize(descPtr)
		slog.Debug("D3D12DeviceX!GetResourceAllocationInfo", "size", size)
		if outPtr != 0 {
			words := unsafe.Slice((*uint64)(osPtr(outPtr)), 2)
			words[0] = size  // SizeInBytes
			words[1] = 65536 // Alignment
		}
		return outPtr
	})
	cbAllocInfo2 := syscall.NewCallback(func(outPtr, this, visible, countArg, descsPtr, eachPtr uintptr) uintptr {
		count := uintptr(uint32(countArg))
		var total uint64
		for i := uintptr(0); i < count; i++ {
			// D3D12_RESOURCE_DESC1 fait 72 octets (56 + SamplerFeedbackMipRegion)
			size := uint64(65536)
			if descsPtr != 0 {
				size = calcDescSize(descsPtr + i*72)
			}
			if eachPtr != 0 {
				e := unsafe.Slice((*uint64)(osPtr(eachPtr+i*24)), 3)
				e[0] = total // Offset
				e[1] = 65536 // Alignment
				e[2] = size  // SizeInBytes
			}
			total += size
		}
		if total == 0 {
			total = 65536
		}
		slog.Debug("D3D12DeviceX!GetResourceAllocationInfo2", "count", count, "total", total)
		if outPtr != 0 {
			words := unsafe.Slice((*uint64)(osPtr(outPtr)), 2)
			words[0] = total
			words[1] = 65536
		}
		return outPtr
	})
	cbCopyableFootprints := syscall.NewCallback(func(this, descPtr, firstSub, numSub, baseOffset, layoutsPtr, numRowsPtr, rowSizePtr, totalBytesPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!GetCopyableFootprints", "numSub", numSub)
		w := uint64(256)
		h := uint32(1)
		fmtID := uint32(0)
		if descPtr != 0 {
			if ww := *(*uint64)(osPtr(descPtr + 16)); ww > 0 {
				w = ww
			}
			if hh := *(*uint32)(osPtr(descPtr + 24)); hh > 0 {
				h = hh
			}
			fmtID = *(*uint32)(osPtr(descPtr + 32))
		}
		rowPitch := uint32((w*4 + 255) &^ 255)
		if rowPitch < 256 {
			rowPitch = 256
		}
		offset := uint64(baseOffset)
		for i := uintptr(0); i < numSub; i++ {
			if layoutsPtr != 0 {
				// D3D12_PLACED_SUBRESOURCE_FOOTPRINT (32 bytes): Offset u64, Format u32, Width u32, Height u32, Depth u32, RowPitch u32
				base := layoutsPtr + i*32
				*(*uint64)(osPtr(base + 0)) = offset
				*(*uint32)(osPtr(base + 8)) = fmtID
				*(*uint32)(osPtr(base + 12)) = uint32(w)
				*(*uint32)(osPtr(base + 16)) = h
				*(*uint32)(osPtr(base + 20)) = 1
				*(*uint32)(osPtr(base + 24)) = rowPitch
			}
			if numRowsPtr != 0 {
				*(*uint32)(osPtr(numRowsPtr + i*4)) = h
			}
			if rowSizePtr != 0 {
				*(*uint64)(osPtr(rowSizePtr + i*8)) = uint64(rowPitch)
			}
			offset += uint64(rowPitch) * uint64(h)
			offset = (offset + 511) &^ 511
		}
		if totalBytesPtr != 0 {
			*(*uint64)(osPtr(totalBytesPtr)) = offset - uint64(baseOffset)
		}
		return 0
	})
	allocCommittedVA := func(heapProps, descPtr uintptr) uint64 {
		heapKind := uint32(1)
		if heapProps != 0 {
			heapKind = *(*uint32)(osPtr(heapProps))
		}
		size := uint64(65536)
		if descPtr != 0 {
			dim := *(*uint32)(osPtr(descPtr))
			w := *(*uint64)(osPtr(descPtr + 16))
			h := uint64(*(*uint32)(osPtr(descPtr + 24)))
			if dim == 1 && w > 0 {
				size = (w + 65535) &^ 65535
			} else if w > 0 && h > 0 {
				s := w * h * 4
				if s < 65536 {
					s = 65536
				}
				size = (s + 65535) &^ 65535
			}
		}
		return xmemAllocCommitted(size, heapKind)
	}
	cbCreateCommitted := syscall.NewCallback(func(this, heapProps, heapFlags, desc, state, clearVal, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateCommittedResource")
		va := allocCommittedVA(heapProps, desc)
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newResource(va, desc)
		}
		return hresultOK
	})
	cbCreateCommitted3 := syscall.NewCallback(func(this, heapProps, heapFlags, desc, layout, clearVal, protected, castCount, castFmts, iid, outPtr uintptr) uintptr {
		var dim, h, fmtID uint32
		var w uint64
		if desc != 0 {
			dim = *(*uint32)(osPtr(desc))
			w = *(*uint64)(osPtr(desc + 16))
			h = *(*uint32)(osPtr(desc + 24))
			fmtID = *(*uint32)(osPtr(desc + 32))
		}
		va := allocCommittedVA(heapProps, desc)
		res := newResource(va, desc)
		slog.Info("D3D12DeviceX!CreateCommittedResource3", "dim", dim, "w", w, "h", h, "fmt", fmtID, "va", fmt.Sprintf("0x%X", va), "res", fmt.Sprintf("0x%X", res))
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = res
		}
		return hresultOK
	})
	cbCreatePlaced := syscall.NewCallback(func(this, heap, offset, desc, state, clearVal, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreatePlacedResource")
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newResource(0, desc)
		}
		return hresultOK
	})
	cbCreatePlacedAtAddr := syscall.NewCallback(func(this, gpuAddr, desc, state, clearVal, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreatePlacedResourceX", "gpuAddr", gpuAddr)
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newResource(uint64(gpuAddr), desc)
		}
		return hresultOK
	})
	cbCreateFence := syscall.NewCallback(func(this, initVal, flags, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateFence", "init", initVal)
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newFence(uint64(initVal))
		}
		return hresultOK
	})
	cbCreateQueryHeap := syscall.NewCallback(func(this, desc, iid, outPtr uintptr) uintptr {
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newGenericChild("ID3D12QueryHeapX")
		}
		return hresultOK
	})
	cbCreateCmdSig := syscall.NewCallback(func(this, desc, rootSig, iid, outPtr uintptr) uintptr {
		if outPtr != 0 {
			obj := newGenericChild("ID3D12CommandSignatureX")
			*(*uintptr)(osPtr(outPtr)) = obj
			if obj != 0 && desc >= 0x10000 && isGuestReadable(desc, 16) {
				byteStride := *(*uint32)(osPtr(desc + 0))
				numArgs := *(*uint32)(osPtr(desc + 4))
				pArgs := *(*uintptr)(osPtr(desc + 8))
				if numArgs > 0 && numArgs <= 16 && pArgs >= 0x10000 && isGuestReadable(pArgs, uint64(numArgs)*16) {
					var cs cmdSigDesc
					cs.byteStride = byteStride
					var curOff uint32
					var argTypes []uint32
					for i := uint32(0); i < numArgs; i++ {
						ap := pArgs + uintptr(i)*16
						argType := *(*uint32)(osPtr(ap + 0))
						argTypes = append(argTypes, argType)
						switch argType {
						case 0: // DRAW
							cs.kind = 0
							cs.argOffset = curOff
							cs.valid = true
							curOff += 16
						case 1: // DRAW_INDEXED
							cs.kind = 1
							cs.argOffset = curOff
							cs.valid = true
							curOff += 20
						case 2: // DISPATCH
							cs.kind = 2
							cs.argOffset = curOff
							cs.valid = true
							curOff += 12
						case 3, 4: // VERTEX_BUFFER_VIEW, INDEX_BUFFER_VIEW
							curOff += 16
						case 5: // CONSTANT
							numVals := *(*uint32)(osPtr(ap + 12))
							if numVals <= 64 {
								curOff += numVals * 4
							}
						case 6, 7, 8: // CBV, SRV, UAV
							curOff += 8
						case 10: // DISPATCH_MESH
							cs.kind = 10
							cs.argOffset = curOff
							cs.valid = true
							curOff += 12
						}
					}
					if cs.valid {
						st.mu.Lock()
						st.cmdSigs[obj] = cs
						nSigs := len(st.cmdSigs)
						st.mu.Unlock()
						if nSigs <= 12 {
							slog.Info("ID3D12DeviceX!CreateCommandSignature",
								"sig", fmt.Sprintf("0x%X", obj), "stride", byteStride, "args", argTypes, "kind", cs.kind)
						}
					}
				}
			}
		}
		return hresultOK
	})
	cbCreateHeap := syscall.NewCallback(func(this, desc, iid, outPtr uintptr) uintptr {
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newGenericChild("ID3D12HeapX")
		}
		return hresultOK
	})

	cbCheckFeatureSupport := syscall.NewCallback(func(this, featureArg, dataPtr, dataSizeArg uintptr) uintptr {
		feature := uint32(featureArg)
		dataSize := uint32(dataSizeArg)
		slog.Debug("D3D12DeviceX!CheckFeatureSupport", "feature", feature, "size", dataSize)
		if dataPtr == 0 {
			return hresultInvalidArg
		}
		switch feature {
		case 0: // D3D12_FEATURE_D3D12_OPTIONS (64 bytes = 16 u32)
			if dataSize == 64 {
				opts := [16]uint32{
					1, 1, 2, 3, 3, 1, 1, 1,
					3, 40, 0, 0, 0, 0, 1, 2,
				}
				dst := unsafe.Slice((*uint32)(osPtr(dataPtr)), 16)
				copy(dst, opts[:])
				return hresultOK
			}
		case 1: // D3D12_FEATURE_ARCHITECTURE (16 bytes)
			if dataSize == 16 {
				a := unsafe.Slice((*uint32)(osPtr(dataPtr)), 4)
				a[1], a[2], a[3] = 0, 1, 1 // UMA, CacheCoherentUMA
				return hresultOK
			}
		case 2: // D3D12_FEATURE_FEATURE_LEVELS (24 bytes)
			if dataSize == 24 {
				// { NumFeatureLevels u32, _pad u32, pFeatureLevelsRequested ptr, MaxSupportedFeatureLevel u32 }
				*(*uint32)(osPtr(dataPtr + 16)) = 0xC200 // D3D_FEATURE_LEVEL_12_2
				return hresultOK
			}
		case 3: // D3D12_FEATURE_FORMAT_SUPPORT (12 bytes)
			if dataSize == 12 {
				q := unsafe.Slice((*uint32)(osPtr(dataPtr)), 3)
				q[1] = 0x7FFFFFFF
				q[2] = 0xFFFF
				return hresultOK
			}
		case 4: // D3D12_FEATURE_MULTISAMPLE_QUALITY_LEVELS (16 bytes)
			if dataSize == 16 {
				q := unsafe.Slice((*uint32)(osPtr(dataPtr)), 4)
				if q[1] == 1 || q[1] == 2 || q[1] == 4 || q[1] == 8 {
					q[3] = 1
				} else {
					q[3] = 0
				}
				return hresultOK
			}
		default:
			slog.Warn("D3D12DeviceX!CheckFeatureSupport non implémenté", "feature", feature, "size", dataSize)
		}
		return hresultOK
	})

	cbCreateShaderCacheSession := syscall.NewCallback(func(this, desc, iid, outPtr uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateShaderCacheSession")
		if outPtr != 0 {
			*(*uintptr)(osPtr(outPtr)) = newGenericChild("ID3D12ShaderCacheSession")
		}
		return hresultOK
	})

	var nextFrameToken atomic.Uint64
	nextFrameToken.Store(1)

	var (
		winmmDLL            = syscall.NewLazyDLL("winmm.dll")
		procTimeBeginPeriod = winmmDLL.NewProc("timeBeginPeriod")
		framePacerMu        sync.Mutex
		nextFrameDeadline   time.Time
		framePeriod         = 16667 * time.Microsecond // 60 Hz par défaut
	)
	if procTimeBeginPeriod.Find() == nil {
		_, _, _ = procTimeBeginPeriod.Call(1) // résolution timer Windows 1 ms (indispensable pour le streaming audio Bink2/Opus)
	}
	cbSetFrameInterval := syscall.NewCallback(func(this, output, interval, period, flags uintptr) uintptr {
		p := uint32(period)
		framePacerMu.Lock()
		if p >= 4000 && p <= 50000 {
			framePeriod = time.Duration(p) * time.Microsecond
		}
		framePacerMu.Unlock()
		slog.Debug("D3D12DeviceX!SetFrameIntervalX", "interval", interval, "period", p)
		return hresultOK
	})
	cbScheduleFrameEvent := syscall.NewCallback(func(this, eventType, offset, flags uintptr) uintptr {
		slog.Debug("D3D12DeviceX!ScheduleFrameEventX", "event", eventType)
		return hresultOK
	})
	cbWaitFrameEvent := syscall.NewCallback(func(this, eventType, timeout, reserved, flags, outToken uintptr) uintptr {
		inWaitFrame.Store(true)
		defer inWaitFrame.Store(false)
		waitFrameCount.Add(1)
		now := time.Now()
		framePacerMu.Lock()
		period := framePeriod
		if nextFrameDeadline.IsZero() || now.After(nextFrameDeadline.Add(period*2)) {
			nextFrameDeadline = now.Add(period)
		} else {
			nextFrameDeadline = nextFrameDeadline.Add(period)
		}
		wait := time.Until(nextFrameDeadline)
		framePacerMu.Unlock()
		if wait > 0 {
			time.Sleep(wait)
		}
		tok := nextFrameToken.Add(1)
		slog.Debug("D3D12DeviceX!WaitFrameEventX", "event", eventType, "token", tok)
		if outToken != 0 {
			*(*uint64)(osPtr(outToken)) = tok
		}
		return hresultOK
	})
	cbGetFrameStats := syscall.NewCallback(func(this, token, ty, countPtr, outStats uintptr) uintptr {
		slog.Debug("D3D12DeviceX!GetFrameStatisticsX", "token", token, "ty", uint32(ty))
		if countPtr >= 0x10000 {
			*(*uint32)(osPtr(countPtr)) = 1
		}
		if outStats >= 0x10000 {
			b := unsafe.Slice((*byte)(osPtr(outStats)), 64)
			clear(b)
			*(*uint32)(osPtr(outStats + 0)) = uint32(ty)
			now := uint64(time.Now().UnixNano() / 100)
			*(*uint64)(osPtr(outStats + 0x10)) = now
			*(*uint64)(osPtr(outStats + 0x18)) = now
		}
		return hresultOK
	})

	logOK := func(name string) uintptr {
		return syscall.NewCallback(func() uintptr {
			slog.Debug("D3D12DeviceX!" + name)
			return hresultOK
		})
	}

	cbCreateRTV := syscall.NewCallback(func(this, res, descPtr, handle uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateRTV", "res", fmt.Sprintf("0x%X", res), "handle", fmt.Sprintf("0x%X", handle))
		if handle >= 0x10000 {
			*(*uint32)(osPtr(handle + 0)) = 0x52545631 // "RTV1"
			*(*uint32)(osPtr(handle + 4)) = 1
			*(*uintptr)(osPtr(handle + 8)) = res
			if descPtr >= 0x10000 {
				copy(unsafe.Slice((*byte)(osPtr(handle+16)), 24), unsafe.Slice((*byte)(osPtr(descPtr)), 24))
			}
			st.mu.Lock()
			st.rtvResources[handle] = res
			st.mu.Unlock()
		}
		return 0
	})
	cbCreateDSV := syscall.NewCallback(func(this, res, descPtr, handle uintptr) uintptr {
		slog.Debug("D3D12DeviceX!CreateDSV", "res", fmt.Sprintf("0x%X", res), "handle", fmt.Sprintf("0x%X", handle))
		if handle >= 0x10000 {
			*(*uint32)(osPtr(handle + 0)) = 0x44535631 // "DSV1"
			*(*uint32)(osPtr(handle + 4)) = 1
			*(*uintptr)(osPtr(handle + 8)) = res
			if descPtr >= 0x10000 {
				copy(unsafe.Slice((*byte)(osPtr(handle+16)), 24), unsafe.Slice((*byte)(osPtr(descPtr)), 24))
			}
		}
		return 0
	})
	writeSRV2 := func(handle uintptr, gpuVA uint64, w, h, fmtID, dim, swz uint32) {
		if handle < 0x10000 {
			return
		}
		*(*uint32)(osPtr(handle + 0)) = 0x53525632 // "SRV2"
		*(*uint32)(osPtr(handle + 4)) = fmtID
		*(*uint64)(osPtr(handle + 8)) = gpuVA
		*(*uint32)(osPtr(handle + 16)) = w
		*(*uint32)(osPtr(handle + 20)) = h
		*(*uint32)(osPtr(handle + 24)) = dim
		*(*uint32)(osPtr(handle + 28)) = swz
	}
	dxgiFormatElemBytes := func(fmtID uint32) uint64 {
		switch {
		case fmtID >= 1 && fmtID <= 4:
			return 16
		case fmtID >= 5 && fmtID <= 8:
			return 12
		case fmtID >= 9 && fmtID <= 22:
			return 8
		case (fmtID >= 23 && fmtID <= 47) || (fmtID >= 87 && fmtID <= 91):
			return 4
		case fmtID >= 48 && fmtID <= 59:
			return 2
		case fmtID >= 60 && fmtID <= 65:
			return 1
		default:
			return 4
		}
	}
	var srvCount, placedSRVCount atomic.Uint64
	cbCreateSRV := syscall.NewCallback(func(this, res, descPtr, handle uintptr) uintptr {
		srvCount.Add(1)
		var va uint64
		var d xgResourceDesc
		if res != 0 {
			st.mu.Lock()
			va = st.resGPUAddrs[res]
			d = st.resDescs[res]
			st.mu.Unlock()
		}
		fmtID := d.Format
		viewW := d.Width
		if descPtr >= 0x10000 && isGuestReadable(descPtr, 36) {
			if vf := *(*uint32)(osPtr(descPtr)); vf != 0 {
				fmtID = vf
			}
			vdim := *(*uint32)(osPtr(descPtr + 4))
			if vdim == 1 { // D3D12_SRV_DIMENSION_BUFFER
				firstElem := *(*uint64)(osPtr(descPtr + 16))
				numElems := *(*uint32)(osPtr(descPtr + 24))
				stride := *(*uint32)(osPtr(descPtr + 28))
				flags := *(*uint32)(osPtr(descPtr + 32))
				elemSz := uint64(stride)
				if (flags & 1) != 0 { // RAW
					elemSz = 4
				} else if elemSz == 0 {
					elemSz = dxgiFormatElemBytes(fmtID)
				}
				if firstElem > 0 && firstElem < (1<<30) && elemSz <= 4096 {
					va += firstElem * elemSz
				}
				if numElems > 0 && elemSz <= 4096 {
					vb := uint64(numElems) * elemSz
					if vb > 0 && vb < (1<<32) {
						viewW = vb
					}
				}
			}
		}
		writeSRV2(handle, va, uint32(viewW), d.Height, fmtID, d.Dimension, (d.Layout&0xFFFF)|(uint32(d.Mips)<<16))
		if d.Dimension == 1 && va >= 0x10000 && viewW > 0 {
			gpu.RegisterHostGPUBuffer(va, viewW)
		}
		return 0
	})
	cbCreatePlacedSRV := syscall.NewCallback(func(this, resDescPtr, srvDescPtr, handle uintptr) uintptr {
		n := placedSRVCount.Add(1)
		var d xgResourceDesc
		if resDescPtr >= 0x10000 {
			d = *(*xgResourceDesc)(osPtr(resDescPtr))
		}
		var va uint64
		fmtID := d.Format
		viewW := d.Width
		if srvDescPtr >= 0x10000 {
			// Sur Xbox Series (CreatePlacedShaderResourceView, slot 70 / 0x230), l'adresse GPU 64-bit
			// est stockée dans srvDescPtr + 40 (desc[10..11]), juste après les 40 octets D3D12_SHADER_RESOURCE_VIEW_DESC.
			va = *(*uint64)(osPtr(srvDescPtr + 40))
			if vf := *(*uint32)(osPtr(srvDescPtr)); vf != 0 {
				fmtID = vf
			}
			vdim := *(*uint32)(osPtr(srvDescPtr + 4))
			if vdim == 1 { // D3D12_SRV_DIMENSION_BUFFER
				firstElem := *(*uint64)(osPtr(srvDescPtr + 16))
				numElems := *(*uint32)(osPtr(srvDescPtr + 24))
				stride := *(*uint32)(osPtr(srvDescPtr + 28))
				flags := *(*uint32)(osPtr(srvDescPtr + 32))
				elemSz := uint64(stride)
				if (flags & 1) != 0 {
					elemSz = 4
				} else if elemSz == 0 {
					elemSz = dxgiFormatElemBytes(fmtID)
				}
				if firstElem > 0 && firstElem < (1<<30) && elemSz <= 4096 {
					va += firstElem * elemSz
				}
				if numElems > 0 && elemSz <= 4096 {
					vb := uint64(numElems) * elemSz
					if vb > 0 && vb < (1<<32) {
						viewW = vb
					}
				}
			}
		}
		if gpuTrace && n <= 6 && d.Dimension == 3 {
			slog.Info("GPU_TRACE CreatePlacedSRV(Tex2D)", "n", n, "va", fmt.Sprintf("0x%X", va), "w", d.Width, "h", d.Height, "fmt", fmtID, "layout", fmt.Sprintf("0x%X", d.Layout))
		}
		writeSRV2(handle, va, uint32(viewW), d.Height, fmtID, d.Dimension, (d.Layout&0xFFFF)|(uint32(d.Mips)<<16))
		if d.Dimension == 1 && va >= 0x10000 && viewW > 0 {
			gpu.RegisterHostGPUBuffer(va, viewW)
		}
		return 0
	})
	cbCreateUAV := syscall.NewCallback(func(this, res, counter, descPtr, handle uintptr) uintptr {
		if uiOnlyFast {
			return 0
		}
		slog.Debug("D3D12DeviceX!CreateUAV", "res", fmt.Sprintf("0x%X", res), "handle", fmt.Sprintf("0x%X", handle))
		if handle >= 0x10000 {
			var va uint64
			var dim uint32 = 1
			var w, ht uint32
			var fmtID uint32
			if res != 0 {
				st.mu.Lock()
				va = st.resGPUAddrs[res]
				if d, ok := st.resDescs[res]; ok {
					if d.Dimension != 0 {
						dim = d.Dimension
					}
					w, ht = uint32(d.Width), d.Height
					fmtID = d.Format
				}
				st.mu.Unlock()
			}
			// Si le UAV desc précise ViewDimension == TEXTURE2D (4) ou TEXTURE2DARRAY (5), forcer dim=3 ;
			// si BUFFER (1), appliquer FirstElement * elemSize sur l'adresse GPU !
			if descPtr >= 0x10000 && isGuestReadable(descPtr, 36) {
				if vf := *(*uint32)(osPtr(descPtr)); vf != 0 {
					fmtID = vf
				}
				vdim := *(*uint32)(osPtr(descPtr + 4))
				if vdim == 4 || vdim == 5 {
					dim = 3
				} else if vdim == 1 { // D3D12_UAV_DIMENSION_BUFFER
					dim = 1
					firstElem := *(*uint64)(osPtr(descPtr + 8))
					numElems := *(*uint32)(osPtr(descPtr + 16))
					stride := *(*uint32)(osPtr(descPtr + 20))
					flags := *(*uint32)(osPtr(descPtr + 32))
					elemSz := uint64(stride)
					if (flags & 1) != 0 { // RAW
						elemSz = 4
					} else if elemSz == 0 {
						elemSz = dxgiFormatElemBytes(fmtID)
					}
					if firstElem > 0 && firstElem < (1<<30) && elemSz <= 4096 {
						va += firstElem * elemSz
					}
					if numElems > 0 && elemSz <= 4096 {
						vb := uint64(numElems) * elemSz
						if vb > 0 && vb < (1<<32) {
							w = uint32(vb)
						}
					}
				}
			}
			*(*uint32)(osPtr(handle + 0)) = 0x55415631 // "UAV1"
			*(*uint32)(osPtr(handle + 4)) = dim
			*(*uint32)(osPtr(handle + 8)) = w
			*(*uint32)(osPtr(handle + 12)) = ht
			*(*uintptr)(osPtr(handle + 16)) = res
			*(*uint64)(osPtr(handle + 24)) = va
		}
		return 0
	})
	cbCreateCBV := syscall.NewCallback(func(this, descPtr, handle uintptr) uintptr {
		if handle >= 0x10000 {
			*(*uint32)(osPtr(handle + 0)) = 0x43425631 // "CBV1"
			if descPtr >= 0x10000 {
				copy(unsafe.Slice((*byte)(osPtr(handle+8)), 16), unsafe.Slice((*byte)(osPtr(descPtr)), 16))
				va := *(*uint64)(osPtr(descPtr))
				sz := *(*uint32)(osPtr(descPtr + 8))
				if va >= 0x10000 && sz > 0 {
					gpu.RegisterHostGPUBuffer(va, uint64(sz))
				}
			}
		}
		return 0
	})
	var nextPagePool atomic.Uint64
	cbRegisterPagePool := syscall.NewCallback(func(this, addr, pages, outHandle uintptr) uintptr {
		if outHandle == 0 || uint32(pages) == 0 {
			return hresultInvalidArg
		}
		id := nextPagePool.Add(1)
		*(*uintptr)(osPtr(outHandle)) = uintptr(id)
		slog.Debug("D3D12DeviceX!RegisterPagePool", "addr", fmt.Sprintf("0x%X", addr), "pages", uint32(pages), "handle", id)
		return hresultOK
	})
	cbCopyDescs := syscall.NewCallback(func(this, numDstArg, dstStarts, dstSizes, numSrcArg, srcStarts, srcSizes, heapType uintptr) uintptr {
		numDst := int(uint32(numDstArg))
		numSrc := int(uint32(numSrcArg))
		if numDst == 0 || numSrc == 0 || dstStarts == 0 || srcStarts == 0 {
			return 0
		}
		stride := uintptr(128)
		switch uint32(heapType) {
		case 0:
			stride = 32
		case 1:
			stride = 16
		}
		dStarts := unsafe.Slice((*uintptr)(osPtr(dstStarts)), numDst)
		sStarts := unsafe.Slice((*uintptr)(osPtr(srcStarts)), numSrc)
		var dSizes, sSizes []uint32
		if dstSizes != 0 {
			dSizes = unsafe.Slice((*uint32)(osPtr(dstSizes)), numDst)
		}
		if srcSizes != 0 {
			sSizes = unsafe.Slice((*uint32)(osPtr(srcSizes)), numSrc)
		}
		di, doff := 0, uintptr(0)
		si, soff := 0, uintptr(0)
		for di < numDst && si < numSrc {
			dn := uintptr(1)
			if dSizes != nil {
				dn = uintptr(dSizes[di])
			}
			sn := uintptr(1)
			if sSizes != nil {
				sn = uintptr(sSizes[si])
			}
			dRem := dn - doff
			sRem := sn - soff
			if dRem == 0 {
				di++
				doff = 0
				continue
			}
			if sRem == 0 {
				si++
				soff = 0
				continue
			}
			chunk := dRem
			if sRem < chunk {
				chunk = sRem
			}
			if dStarts[di] >= 0x10000 && sStarts[si] >= 0x10000 {
				copy(
					unsafe.Slice((*byte)(osPtr(dStarts[di]+doff*stride)), chunk*stride),
					unsafe.Slice((*byte)(osPtr(sStarts[si]+soff*stride)), chunk*stride),
				)
			}
			doff += chunk
			soff += chunk
		}
		return 0
	})
	cbCopyDescSimple := syscall.NewCallback(func(this, num, dstStart, srcStart, heapType uintptr) uintptr {
		cnt := uintptr(uint32(num))
		if cnt == 0 || dstStart < 0x10000 || srcStart < 0x10000 {
			return 0
		}
		stride := uintptr(128)
		switch uint32(heapType) {
		case 0:
			stride = 32
		case 1:
			stride = 16
		}
		n := cnt * stride
		copy(unsafe.Slice((*byte)(osPtr(dstStart)), n), unsafe.Slice((*byte)(osPtr(srcStart)), n))
		return 0
	})

	var placedUAVCount atomic.Uint64
	cbCreatePlacedUAV := syscall.NewCallback(func(this, resDescPtr, uavDescPtr, handle uintptr) uintptr {
		if uiOnlyFast {
			return 0
		}
		n := placedUAVCount.Add(1)
		if handle >= 0x10000 {
			var d xgResourceDesc
			if resDescPtr >= 0x10000 {
				d = *(*xgResourceDesc)(osPtr(resDescPtr))
			}
			var va uint64
			viewW := uint32(d.Width)
			fmtID := d.Format
			if uavDescPtr >= 0x10000 {
				va = *(*uint64)(osPtr(uavDescPtr + 40))
				if vf := *(*uint32)(osPtr(uavDescPtr)); vf != 0 {
					fmtID = vf
				}
				vdim := *(*uint32)(osPtr(uavDescPtr + 4))
				if vdim == 1 { // D3D12_UAV_DIMENSION_BUFFER
					firstElem := *(*uint64)(osPtr(uavDescPtr + 8))
					numElems := *(*uint32)(osPtr(uavDescPtr + 16))
					stride := *(*uint32)(osPtr(uavDescPtr + 20))
					flags := *(*uint32)(osPtr(uavDescPtr + 32))
					elemSz := uint64(stride)
					if (flags & 1) != 0 {
						elemSz = 4
					} else if elemSz == 0 {
						elemSz = dxgiFormatElemBytes(fmtID)
					}
					if firstElem > 0 && firstElem < (1<<30) && elemSz <= 4096 {
						va += firstElem * elemSz
					}
					if numElems > 0 && elemSz <= 4096 {
						vb := uint64(numElems) * elemSz
						if vb > 0 && vb < (1<<32) {
							viewW = uint32(vb)
						}
					}
				}
			}
			*(*uint32)(osPtr(handle + 0)) = 0x55415631 // "UAV1"
			*(*uint32)(osPtr(handle + 4)) = d.Dimension
			*(*uint32)(osPtr(handle + 8)) = viewW
			*(*uint32)(osPtr(handle + 12)) = d.Height
			*(*uintptr)(osPtr(handle + 16)) = 0
			*(*uint64)(osPtr(handle + 24)) = va
			if n <= 6 {
				slog.Info("D3D12DeviceX!CreatePlacedUAV (#71) actif", "n", n, "va", fmt.Sprintf("0x%X", va), "dim", d.Dimension, "w", d.Width, "h", d.Height, "fmt", d.Format)
			}
		}
		return hresultOK
	})

	// Allocation de ID3D12DeviceX avec en-tête 0x58 octets (VIctory device.rs)
	// et octet +0x18 = 1 (out_of_line[0] = 1 pour forcer le passage par la vtable).
	st.deviceObj = NewCOMObjectWithHeader("ID3D12DeviceX", 200, 0x58, map[int]uintptr{
		0:   cbDeviceQI,
		3:   cbOK, // GetPrivateData
		4:   cbOK, // SetPrivateData
		5:   cbOK, // SetPrivateDataInterface
		6:   cbOK, // SetName
		7:   cbOne,
		8:   cbCreateQueue,
		9:   cbCreateAllocator,
		10:  cbCreatePSO,
		11:  cbCreateComputePSO,
		12:  cbCreateList,
		13:  cbCheckFeatureSupport,
		14:  cbCreateDescHeap,
		15:  cbDescIncrSize,
		16:  cbCreateRootSig,
		17:  cbCreateCBV,
		18:  cbCreateSRV,
		19:  cbCreateUAV,
		20:  cbCreateRTV,
		21:  cbCreateDSV,
		22:  logOK("CreateSampler"),
		23:  cbCopyDescs,
		24:  cbCopyDescSimple,
		25:  cbAllocInfo,
		26:  cbCustomHeapProps,
		27:  cbCreateCommitted,
		28:  cbCreateHeap,
		29:  cbCreatePlaced,
		36:  cbCreateFence,
		38:  cbCopyableFootprints,
		39:  cbCreateQueryHeap,
		41:  cbCreateCmdSig,
		48:  cbCreateQueue,        // CreateCommandQueueX
		52:  cbOK,                 // SetDebugFlagsX
		55:  cbCreateDerivedPSOX,  // CreateDerivedPipelineStateX (6 args)
		56:  cbSerializePSOX,      // SerializeGraphicsPipelineStateX
		57:  cbDeserializePSOX,    // DeserializeGraphicsPipelineStateX
		60:  cbCreateGraphicsPSOX, // CreateGraphicsPipelineStateX (6 args)
		61:  logOK("CreateSampler2"),
		62:  cbCreateComputePSOX, // CreateComputePipelineStateX (6 args)
		66:  cbSerializePSOX,     // SerializeComputePipelineStateX
		67:  cbDeserializePSOX,   // DeserializeComputePipelineStateX
		69:  cbOK,                // Debug filter
		70:  cbCreatePlacedSRV,
		71:  cbCreatePlacedUAV,
		73:  cbCreateListX, // CreateCommandListX
		74:  cbRegisterPagePool,
		75:  logOK("UnregisterPagePool"),
		76:  cbCreateCommitted,
		78:  cbSetFrameInterval,
		79:  cbScheduleFrameEvent,
		80:  cbWaitFrameEvent,
		81:  cbGetFrameStats,
		86:  cbCreatePSOStream,
		108: cbAllocInfo2,
		118: cbCreateShaderCacheSession,
		127: cbCreateCommitted3,
		133: cbCreatePlacedAtAddr,
	})

	// Active le drapeau out_of_line à +0x18 (vérifié par VIctory)
	if st.deviceObj != 0 {
		*(*uint32)(osPtr(st.deviceObj + 0x18)) = 1
	}

	slog.Debug("ID3D12DeviceX initialisé (en-tête 0x58, out_of_line=1, 160 slots)")
	return st.deviceObj
}

func (st *d3d12xState) rootParamOffLocked(rootSig uintptr, rootIdx uint32) uint32 {
	// Emplacements fixes de 2 dwords par RootSlot dans UserData[0..15] (d = 0..1),
	// + extension sans collision dans UserData[16..63] pour les Root32BitConstants d = 2..7 !
	return rootIdx * 2
}

// parseRTS0UserDataOffsets extrait l'offset dword UserData de chaque paramètre racine depuis un blob DXBC RTS0.
// Format DXBC standard : en-tête 32B -> table d'offsets de parties -> partie "RTS0" ->
// { version u32, numParams u32, paramsOff u32, ... } -> entrées 12B { type u32, vis u32, payloadOff u32 }.
func parseRTS0UserDataOffsets(blob []byte) []uint32 {
	if len(blob) < 36 || string(blob[0:4]) != "DXBC" {
		return nil
	}
	numParts := binary.LittleEndian.Uint32(blob[28:32])
	if numParts == 0 || numParts > 64 || 32+int(numParts)*4 > len(blob) {
		return nil
	}
	var rts []byte
	for i := uint32(0); i < numParts; i++ {
		pOff := int(binary.LittleEndian.Uint32(blob[32+i*4 : 36+i*4]))
		if pOff < 0 || pOff+8 > len(blob) {
			continue
		}
		if string(blob[pOff:pOff+4]) == "RTS0" {
			pLen := int(binary.LittleEndian.Uint32(blob[pOff+4 : pOff+8]))
			if pOff+8+pLen <= len(blob) {
				rts = blob[pOff+8 : pOff+8+pLen]
			}
			break
		}
	}
	if len(rts) < 12 {
		return nil
	}
	numParams := binary.LittleEndian.Uint32(rts[4:8])
	paramsOff := binary.LittleEndian.Uint32(rts[8:12])
	if numParams == 0 || numParams > 64 || uint64(paramsOff)+uint64(numParams)*12 > uint64(len(rts)) {
		return nil
	}
	offs := make([]uint32, numParams)
	cur := uint32(0)
	for i := uint32(0); i < numParams; i++ {
		offs[i] = cur
		e := paramsOff + i*12
		pType := binary.LittleEndian.Uint32(rts[e : e+4])
		pPay := binary.LittleEndian.Uint32(rts[e+8 : e+12])
		switch pType {
		case 0: // D3D12_ROOT_PARAMETER_TYPE_DESCRIPTOR_TABLE -> 1 dword
			cur += 1
		case 1: // D3D12_ROOT_PARAMETER_TYPE_32BIT_CONSTANTS -> Num32BitValues dwords
			if uint64(pPay)+12 <= uint64(len(rts)) {
				n := binary.LittleEndian.Uint32(rts[pPay+8 : pPay+12])
				if n == 0 {
					n = 1
				}
				cur += n
			} else {
				cur += 1
			}
		case 2, 3, 4: // CBV / SRV / UAV (pointeur GPU 64-bit) -> 2 dwords
			cur += 2
		default:
			cur += 1
		}
	}
	return offs
}
