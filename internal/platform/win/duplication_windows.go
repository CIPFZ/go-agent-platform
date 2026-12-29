//go:build windows

package win

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Desktop Duplication (DXGI 1.2) called through COM vtables. Compared with
// ffmpeg's ddagrab it tells which parts of the desktop changed, returns
// nothing while nothing changes, and works on adapters without video support
// (a virtual machine's Microsoft Basic Render Driver), where ddagrab cannot
// create its device.

var (
	dxgi  = windows.NewLazySystemDLL("dxgi.dll")
	d3d11 = windows.NewLazySystemDLL("d3d11.dll")

	procCreateDXGIFactory1 = dxgi.NewProc("CreateDXGIFactory1")
	procD3D11CreateDevice  = d3d11.NewProc("D3D11CreateDevice")

	iidIDXGIFactory1   = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	iidIDXGIOutput1    = windows.GUID{Data1: 0x00cddea8, Data2: 0x939b, Data3: 0x4b83, Data4: [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidID3D11Texture2D = windows.GUID{Data1: 0x6f15aaf2, Data2: 0xd208, Data3: 0x4e89, Data4: [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
)

// Vtable slots, counting inherited methods.
const (
	slotQueryInterface = 0

	slotFactoryEnumAdapters1 = 12 // IDXGIFactory1
	slotAdapterEnumOutputs   = 7  // IDXGIAdapter
	slotOutputGetDesc        = 7  // IDXGIOutput
	slotOutputDuplicate      = 22 // IDXGIOutput1

	// IDXGIOutputDuplication
	slotDupGetDesc    = 7
	slotDupAcquire    = 8
	slotDupDirtyRects = 9
	slotDupMoveRects  = 10
	slotDupMap        = 12
	slotDupUnmap      = 13
	slotDupRelease    = 14

	slotDeviceCreateTexture2D = 5  // ID3D11Device
	slotContextMap            = 14 // ID3D11DeviceContext
	slotContextUnmap          = 15
	slotContextCopyRegion     = 46
	slotTextureGetDesc        = 10 // ID3D11Texture2D
)

const (
	dxgiErrorNotFound    = 0x887a0002
	dxgiErrorAccessLost  = 0x887a0026
	dxgiErrorWaitTimeout = 0x887a0027

	dxgiFormatBGRA8 = 87

	d3dDriverTypeUnknown     = 0
	d3d11CreateBGRASupport   = 0x20
	d3d11SDKVersion          = 7
	d3d11UsageStaging        = 3
	d3d11CPUAccessRead       = 0x20000
	d3d11MapRead             = 1
	dxgiRotationIdentity     = 1
	dxgiRotationUnspecified  = 0
	duplicationMetadataBytes = 16 << 10
)

// ErrDuplicationLost means the duplication ended and has to be opened again:
// the display mode changed, or another desktop (lock screen) was shown.
var ErrDuplicationLost = errors.New("desktop duplication was lost")

type dxgiOutputDesc struct {
	DeviceName  [32]uint16
	Desktop     RECT
	Attached    int32
	Rotation    uint32
	MonitorHMon uintptr
}

type dxgiDuplDesc struct {
	Width, Height       uint32
	RefreshNum, RefrDen uint32
	Format              uint32
	ScanlineOrdering    uint32
	Scaling             uint32
	Rotation            uint32
	InSystemMemory      int32
}

type dxgiFrameInfo struct {
	LastPresentTime     int64
	LastMouseUpdateTime int64
	AccumulatedFrames   uint32
	RectsCoalesced      int32
	ProtectedMasked     int32
	PointerX, PointerY  int32
	PointerVisible      int32
	MetadataSize        uint32
	PointerShapeSize    uint32
}

type dxgiMoveRect struct {
	Source POINT
	Dest   RECT
}

type d3d11TextureDesc struct {
	Width, Height, MipLevels, ArraySize, Format uint32
	SampleCount, SampleQuality                  uint32
	Usage, BindFlags, CPUAccess, Misc           uint32
}

type d3d11Box struct{ Left, Top, Front, Right, Bottom, Back uint32 }

type dxgiMappedRect struct {
	Pitch int32
	Bits  unsafe.Pointer
}

type d3d11Mapped struct {
	Data       unsafe.Pointer
	RowPitch   uint32
	DepthPitch uint32
}

// Duplication captures one monitor. Use it from one goroutine.
type Duplication struct {
	Width, Height int
	// SystemMemory is set when Windows composes the desktop in memory (no
	// GPU), so that frames are read in place.
	SystemMemory bool

	device, context, dup, staging unsafe.Pointer
	primed                        bool
	metadata                      []byte
	dirty                         []RECT
}

// NewDuplication opens the monitor whose desktop rectangle starts at x, y.
func NewDuplication(x, y int) (*Duplication, error) {
	if err := Find(procCreateDXGIFactory1, procD3D11CreateDevice); err != nil {
		return nil, err
	}
	var factory unsafe.Pointer
	if err := hresultError("CreateDXGIFactory1", mustCall(procCreateDXGIFactory1,
		uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory)))); err != nil {
		return nil, err
	}
	defer release(factory)
	for i := uintptr(0); ; i++ {
		var adapter unsafe.Pointer
		hr := comCall(factory, slotFactoryEnumAdapters1, i, uintptr(unsafe.Pointer(&adapter)))
		if uint32(hr) == dxgiErrorNotFound {
			return nil, fmt.Errorf("no graphics adapter shows a monitor at %d,%d", x, y)
		}
		if err := hresultError("EnumAdapters1", hr); err != nil {
			return nil, err
		}
		output, err := findOutput(adapter, x, y)
		if output == nil {
			release(adapter)
			if err != nil {
				return nil, err
			}
			continue
		}
		d, err := duplicate(adapter, output)
		release(output)
		release(adapter)
		return d, err
	}
}

func findOutput(adapter unsafe.Pointer, x, y int) (unsafe.Pointer, error) {
	for j := uintptr(0); ; j++ {
		var output unsafe.Pointer
		if int32(comCall(adapter, slotAdapterEnumOutputs, j, uintptr(unsafe.Pointer(&output)))) < 0 {
			return nil, nil // no more outputs
		}
		var desc dxgiOutputDesc
		if err := hresultError("IDXGIOutput.GetDesc", comCall(output, slotOutputGetDesc, uintptr(unsafe.Pointer(&desc)))); err != nil {
			release(output)
			return nil, err
		}
		if desc.Attached != 0 && int(desc.Desktop.Left) == x && int(desc.Desktop.Top) == y {
			return output, nil
		}
		release(output)
	}
}

func duplicate(adapter, output unsafe.Pointer) (*Duplication, error) {
	d := &Duplication{metadata: make([]byte, duplicationMetadataBytes)}
	// No D3D11_CREATE_DEVICE_VIDEO_SUPPORT: software adapters refuse it.
	if err := hresultError("D3D11CreateDevice", mustCall(procD3D11CreateDevice, uintptr(adapter), d3dDriverTypeUnknown, 0,
		d3d11CreateBGRASupport, 0, 0, d3d11SDKVersion, uintptr(unsafe.Pointer(&d.device)), 0, uintptr(unsafe.Pointer(&d.context)))); err != nil {
		return nil, err
	}
	var output1 unsafe.Pointer
	if err := hresultError("IDXGIOutput1", comCall(output, slotQueryInterface,
		uintptr(unsafe.Pointer(&iidIDXGIOutput1)), uintptr(unsafe.Pointer(&output1)))); err != nil {
		d.Close()
		return nil, err
	}
	err := hresultError("DuplicateOutput", comCall(output1, slotOutputDuplicate, uintptr(d.device), uintptr(unsafe.Pointer(&d.dup))))
	release(output1)
	if err != nil {
		d.Close()
		return nil, err
	}
	var desc dxgiDuplDesc
	comCall(d.dup, slotDupGetDesc, uintptr(unsafe.Pointer(&desc)))
	if desc.Rotation != dxgiRotationIdentity && desc.Rotation != dxgiRotationUnspecified {
		d.Close()
		return nil, errors.New("desktop duplication of a rotated monitor is not supported")
	}
	if desc.Format != dxgiFormatBGRA8 {
		d.Close()
		return nil, fmt.Errorf("desktop duplication delivers pixel format %d, not 8-bit BGRA", desc.Format)
	}
	d.Width, d.Height, d.SystemMemory = int(desc.Width), int(desc.Height), desc.InSystemMemory != 0
	return d, nil
}

// Next waits up to timeout for the desktop to change. When it did, read is
// called with the image (BGRA, stride bytes per row) and the rectangles that
// changed since the previous call; pix is valid only during the call. A
// moving pointer alone is not a change. also, which may be nil, names
// rectangles wanted besides the changed ones, given when the image was
// composed (Ticks).
func (d *Duplication) Next(timeout time.Duration, also func(composed int64) []RECT, read func(pix []byte, stride int, dirty []RECT)) (bool, error) {
	var info dxgiFrameInfo
	var resource unsafe.Pointer
	hr := comCall(d.dup, slotDupAcquire, uintptr(max(timeout.Milliseconds(), 0)), uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&resource)))
	switch uint32(hr) {
	case 0:
	case dxgiErrorWaitTimeout:
		return false, nil
	case dxgiErrorAccessLost:
		return false, ErrDuplicationLost
	default:
		return false, hresultError("AcquireNextFrame", hr)
	}
	changed, err := d.readFrame(resource, &info, also, read)
	release(resource)
	// Not held until the next call, as the documentation advises: changes
	// made meanwhile would then only show with the composition after it.
	// Measured, that halved the frame rate of moving content.
	hr = comCall(d.dup, slotDupRelease)
	switch {
	case err != nil:
		return false, err
	case uint32(hr) == dxgiErrorAccessLost:
		return false, ErrDuplicationLost
	}
	return changed, hresultError("ReleaseFrame", hr)
}

func (d *Duplication) readFrame(resource unsafe.Pointer, info *dxgiFrameInfo, also func(int64) []RECT, read func([]byte, int, []RECT)) (bool, error) {
	if info.LastPresentTime == 0 {
		return false, nil // only the pointer moved
	}
	dirty, err := d.changes(info)
	if err == nil && also != nil {
		dirty = append(dirty, also(info.LastPresentTime)...)
	}
	if err != nil || len(dirty) == 0 {
		return false, err
	}
	if d.SystemMemory {
		err = d.readMapped(dirty, read)
	} else {
		err = d.readStaging(resource, dirty, read)
	}
	if err != nil {
		return false, err
	}
	d.primed = true
	return true, nil
}

// changes lists the changed rectangles; the first frame is all new.
func (d *Duplication) changes(info *dxgiFrameInfo) ([]RECT, error) {
	full := RECT{Right: int32(d.Width), Bottom: int32(d.Height)}
	d.dirty = d.dirty[:0]
	if !d.primed || info.MetadataSize == 0 {
		return append(d.dirty, full), nil
	}
	if int(info.MetadataSize) > len(d.metadata) {
		d.metadata = make([]byte, info.MetadataSize)
	}
	var n uint32
	if err := hresultError("GetFrameMoveRects", comCall(d.dup, slotDupMoveRects, uintptr(len(d.metadata)),
		uintptr(unsafe.Pointer(&d.metadata[0])), uintptr(unsafe.Pointer(&n)))); err != nil {
		return nil, err
	}
	const moveSize, rectSize = int(unsafe.Sizeof(dxgiMoveRect{})), int(unsafe.Sizeof(RECT{}))
	for i := 0; i+moveSize <= int(n); i += moveSize {
		d.dirty = append(d.dirty, (*dxgiMoveRect)(unsafe.Pointer(&d.metadata[i])).Dest)
	}
	if err := hresultError("GetFrameDirtyRects", comCall(d.dup, slotDupDirtyRects, uintptr(len(d.metadata)),
		uintptr(unsafe.Pointer(&d.metadata[0])), uintptr(unsafe.Pointer(&n)))); err != nil {
		return nil, err
	}
	for i := 0; i+rectSize <= int(n); i += rectSize {
		d.dirty = append(d.dirty, *(*RECT)(unsafe.Pointer(&d.metadata[i])))
	}
	keep := d.dirty[:0]
	for _, r := range d.dirty {
		r = RECT{max(r.Left, 0), max(r.Top, 0), min(r.Right, full.Right), min(r.Bottom, full.Bottom)}
		if r.Left < r.Right && r.Top < r.Bottom {
			keep = append(keep, r)
		}
	}
	d.dirty = keep
	return keep, nil
}

func (d *Duplication) readMapped(dirty []RECT, read func([]byte, int, []RECT)) error {
	var m dxgiMappedRect
	if err := hresultError("MapDesktopSurface", comCall(d.dup, slotDupMap, uintptr(unsafe.Pointer(&m)))); err != nil {
		return err
	}
	read(unsafe.Slice((*byte)(m.Bits), int(m.Pitch)*(d.Height-1)+d.Width*4), int(m.Pitch), dirty)
	return hresultError("UnMapDesktopSurface", comCall(d.dup, slotDupUnmap))
}

// readStaging copies the changed parts to a texture the CPU can read.
func (d *Duplication) readStaging(resource unsafe.Pointer, dirty []RECT, read func([]byte, int, []RECT)) error {
	var texture unsafe.Pointer
	if err := hresultError("ID3D11Texture2D", comCall(resource, slotQueryInterface,
		uintptr(unsafe.Pointer(&iidID3D11Texture2D)), uintptr(unsafe.Pointer(&texture)))); err != nil {
		return err
	}
	defer release(texture)
	if d.staging == nil {
		desc := d3d11TextureDesc{Width: uint32(d.Width), Height: uint32(d.Height), MipLevels: 1, ArraySize: 1, Format: dxgiFormatBGRA8,
			SampleCount: 1, Usage: d3d11UsageStaging, CPUAccess: d3d11CPUAccessRead}
		if err := hresultError("CreateTexture2D", comCall(d.device, slotDeviceCreateTexture2D,
			uintptr(unsafe.Pointer(&desc)), 0, uintptr(unsafe.Pointer(&d.staging)))); err != nil {
			return err
		}
	}
	for _, r := range dirty {
		box := d3d11Box{Left: uint32(r.Left), Top: uint32(r.Top), Right: uint32(r.Right), Bottom: uint32(r.Bottom), Back: 1}
		comCall(d.context, slotContextCopyRegion, uintptr(d.staging), 0, uintptr(r.Left), uintptr(r.Top), 0, uintptr(texture), 0, uintptr(unsafe.Pointer(&box)))
	}
	var m d3d11Mapped
	if err := hresultError("Map", comCall(d.context, slotContextMap, uintptr(d.staging), 0, d3d11MapRead, 0, uintptr(unsafe.Pointer(&m)))); err != nil {
		return err
	}
	read(unsafe.Slice((*byte)(m.Data), int(m.RowPitch)*(d.Height-1)+d.Width*4), int(m.RowPitch), dirty)
	comCall(d.context, slotContextUnmap, uintptr(d.staging), 0)
	return nil
}

// Close ends the capture.
func (d *Duplication) Close() {
	for _, p := range []*unsafe.Pointer{&d.staging, &d.dup, &d.context, &d.device} {
		release(*p)
		*p = nil
	}
}

// NewFramePipe returns a pipe holding about size bytes, so that a video
// frame is handed to a child process in few pieces.
func NewFramePipe(size int) (r, w windows.Handle, err error) {
	err = windows.CreatePipe(&r, &w, nil, uint32(size))
	return r, w, err
}
