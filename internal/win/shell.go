//go:build windows

package win

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Shell work and UI Automation need COM on a thread of their own. Each
// kind of work goes through a locked worker thread of its own (comWorker),
// so that a program that does not answer holds up only work of its kind:
// app lists and their icons (shellCOM), the desktop's icons (deskCOM, which
// waits on Explorer), UI Automation (uiaCOM in uia.go, which waits on the
// app it asks). Launching a program takes none of them: each launch has a
// thread of its own that ends with it (onOwnThread in launch.go), so that
// it waits behind no other work, with COM set up as ShellExecute wants it
// (no OLE1 DDE).

var (
	ole32   = windows.NewLazySystemDLL("ole32.dll")
	shell32 = windows.NewLazySystemDLL("shell32.dll")
	gdi32   = windows.NewLazySystemDLL("gdi32.dll")

	pCoInitializeEx              = ole32.NewProc("CoInitializeEx")
	pCoCreateInstance            = ole32.NewProc("CoCreateInstance")
	pCoTaskMemFree               = ole32.NewProc("CoTaskMemFree")
	pSHCreateItemFromParsingName = shell32.NewProc("SHCreateItemFromParsingName")
	pGetDC                       = user32.NewProc("GetDC")
	pReleaseDC                   = user32.NewProc("ReleaseDC")
	pPrintWindow                 = user32.NewProc("PrintWindow")
	pStretchBlt                  = gdi32.NewProc("StretchBlt")
	pSetStretchBltMode           = gdi32.NewProc("SetStretchBltMode")
	pSetBrushOrgEx               = gdi32.NewProc("SetBrushOrgEx")
	pGetWindowRect               = user32.NewProc("GetWindowRect")
	pPostMessageW                = user32.NewProc("PostMessageW")
	pCreateCompatibleDC          = gdi32.NewProc("CreateCompatibleDC")
	pCreateCompatibleBitmap      = gdi32.NewProc("CreateCompatibleBitmap")
	pSelectObject                = gdi32.NewProc("SelectObject")
	pDeleteObject                = gdi32.NewProc("DeleteObject")
	pDeleteDC                    = gdi32.NewProc("DeleteDC")
	pGetDIBits                   = gdi32.NewProc("GetDIBits")
	pGetObjectW                  = gdi32.NewProc("GetObjectW")
)

var (
	iidShellItem             = windows.GUID{Data1: 0x43826d1e, Data2: 0xe718, Data3: 0x42ee, Data4: [8]byte{0xbc, 0x55, 0xa1, 0xe2, 0x61, 0xc3, 0x7b, 0xfe}}
	iidEnumShellItems        = windows.GUID{Data1: 0x70629033, Data2: 0xe363, Data3: 0x4a28, Data4: [8]byte{0xa5, 0x67, 0x0d, 0xb7, 0x80, 0x06, 0xe6, 0xd7}}
	iidShellItemImageFactory = windows.GUID{Data1: 0xbcc18b79, Data2: 0xba16, Data3: 0x442f, Data4: [8]byte{0x80, 0xc4, 0x8a, 0x59, 0xc3, 0x0c, 0x46, 0x3b}}
	bhidEnumItems            = windows.GUID{Data1: 0x94f60519, Data2: 0x2850, Data3: 0x4924, Data4: [8]byte{0xaa, 0x5a, 0xd1, 0x5e, 0x84, 0x86, 0x80, 0x39}}
)

// comJob is one piece of work for a comWorker.
type comJob struct {
	fn   func(obj uintptr)
	done chan struct{} // closed once fn has returned
}

// comWorker runs COM work on a locked thread of its own (a single-threaded
// apartment), one job at a time.
//
// With stuck set, a job still running after that long (a call into a
// program that hangs) costs its thread: the worker goes on with a new one,
// and the old thread ends when the job returns at last, if ever. The job
// then runs on beside the ones after it, so only work that changes nothing
// may be given up on. No more than most threads are left to their jobs at a
// time: with that many, the worker waits until one of them ends.
type comWorker struct {
	name  string
	stuck time.Duration // 0: a job is never given up on
	most  int
	// Run on the worker's thread: start first, open for the object its jobs
	// get (made again before a job while it is 0), and stop last, with that
	// object, when the thread ends.
	start func()
	open  func() uintptr
	stop  func(obj uintptr)

	jobs chan *comJob
	once sync.Once

	mu    sync.Mutex
	gen   int       // the thread that takes the jobs
	cur   *comJob   // the job it runs, if any
	since time.Time // when that job began
	lost  int       // threads given up on whose job has not returned
}

// call runs fn on the worker's thread and waits for it: at most wait, when
// that is not 0. It reports whether fn ran to its end. When not, fn may
// still be running, so what it sets is not to be read.
func (w *comWorker) call(wait time.Duration, fn func(obj uintptr)) bool {
	w.once.Do(func() {
		w.mu.Lock()
		w.gen = 1
		w.mu.Unlock()
		go w.run(1)
	})
	j := &comJob{fn: fn, done: make(chan struct{})}
	if wait <= 0 {
		w.jobs <- j
		<-j.done
		return true
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case w.jobs <- j:
	case <-t.C:
		return false // the thread is still busy with the work before
	}
	select {
	case <-j.done:
		return true
	case <-t.C:
		return false
	}
}

// run takes jobs on a new thread, the worker's gen-th, until the worker
// gives up on it.
func (w *comWorker) run(gen int) {
	// Locked for good: when this goroutine ends, its thread ends with it
	// instead of going back to Go with COM on it.
	runtime.LockOSThread()
	if w.start != nil {
		w.start()
	}
	var obj uintptr
	for {
		j := <-w.jobs
		began := time.Now()
		w.mu.Lock()
		w.cur, w.since = j, began
		w.mu.Unlock()
		var watch *time.Timer
		if w.stuck > 0 {
			watch = time.AfterFunc(w.stuck, func() { w.giveUp(gen, j) })
		}
		func() {
			defer func() { _ = recover() }()
			if obj == 0 && w.open != nil {
				obj = w.open()
			}
			j.fn(obj)
		}()
		if watch != nil {
			watch.Stop()
		}
		close(j.done)
		w.mu.Lock()
		mine := w.gen == gen
		if mine {
			w.cur = nil
		} else {
			w.lost--
		}
		w.mu.Unlock()
		if !mine {
			comLog("COM: a %s call given up on returned after %v", w.name, time.Since(began).Round(time.Second))
			break
		}
	}
	if w.stop != nil {
		w.stop(obj)
	}
}

// giveUp leaves thread gen to its job j if it still runs it, and has a new
// thread take the jobs after it. With most threads given up on already, it
// looks again later.
func (w *comWorker) giveUp(gen int, j *comJob) {
	w.mu.Lock()
	if w.gen != gen || w.cur != j {
		w.mu.Unlock()
		return // the job is done
	}
	if w.lost >= w.most {
		w.mu.Unlock()
		time.AfterFunc(w.stuck, func() { w.giveUp(gen, j) })
		return
	}
	w.gen++
	w.lost++
	w.cur = nil
	took := time.Since(w.since)
	go w.run(w.gen)
	w.mu.Unlock()
	comLog("COM: a %s call has not returned in %v: a new thread takes the work after it", w.name, took.Round(time.Second))
}

// COMLog, when set, hears when a COM worker gives up on a thread whose call
// does not return, and when such a call returns at last. The workers read
// it without a lock: set it before any COM work (the host: as it opens its
// log).
var COMLog func(format string, a ...any)

func comLog(format string, a ...any) {
	if COMLog != nil {
		COMLog(format, a...)
	}
}

var (
	// deskCOM is the thread onCOM and onCOMWithin run work on: the
	// desktop's icons (desktop.go). Its work is never given up on: it
	// changes Explorer's view one step after another, and a step left
	// running on a thread given up on would land among the ones after it
	// (the icons could stay arranged for a phone after they were put back).
	// Nor is a call into Explorer cancelled (CoCancelCall): not every step
	// there is checked for failing, so a Restore cut short could say the
	// icons are back when they are not. An Explorer that hangs holds up
	// only this work, and the callers that wait for it with a limit
	// (onCOMWithin) not for good.
	deskCOM = &comWorker{name: "desktop", start: comEnter, stop: comLeave, jobs: make(chan *comJob)}
	// shellCOM lists apps and draws their icons, which only reads: a call
	// that hangs (a shortcut on a share that does not answer) is given up on.
	shellCOM = &comWorker{name: "shell", stuck: 10 * time.Second, most: 4, start: comEnter, stop: comLeave, jobs: make(chan *comJob)}
)

// comEnter makes the calling thread a single-threaded apartment.
func comEnter() {
	const coinitApartmentThreaded = 0x2
	pCoInitializeEx.Call(0, coinitApartmentThreaded)
}

// comLeave ends COM on a worker's thread that ends.
func comLeave(uintptr) {
	ole32.NewProc("CoUninitialize").Call()
}

// onCOM runs fn on deskCOM's thread and waits for it.
func onCOM(fn func()) {
	deskCOM.call(0, func(uintptr) { fn() })
}

// How long the desktop's icons are waited for (onCOMWithin) where a wait
// for good would hold up more: deskSnapWait for their snapshot as a
// session starts (the display's lock is held meanwhile), deskWait for
// their arranging and putting back (CloseSession waits for the latter). The
// putting back may come right behind an arranging, which takes seconds.
const (
	deskSnapWait = 3 * time.Second
	deskWait     = 15 * time.Second
)

// onCOMWithin runs fn on deskCOM's thread as onCOM does, but waits at most
// wait; an error says fn did not finish in that time. When the thread is
// still busy with work before (an Explorer that hangs), fn is not run at
// all; when it began, it runs on to its end with the caller gone, and what
// it sets is not to be read. Either way the work after it keeps its order.
func onCOMWithin(wait time.Duration, fn func()) error {
	if deskCOM.call(wait, func(uintptr) { fn() }) {
		return nil
	}
	return fmt.Errorf("no answer from Explorer within %v", wait)
}

// onShell runs fn on shellCOM's thread and waits for it.
func onShell(fn func()) {
	shellCOM.call(0, func(uintptr) { fn() })
}

func vtbl(obj uintptr) *[64]uintptr {
	return (*[64]uintptr)(unsafe.Pointer(*(*uintptr)(unsafe.Pointer(obj))))
}

// comCall calls method idx of a COM object. Its arguments are often the
// addresses of the caller's variables, for results: uintptrescapes moves
// those to the heap, as a uintptr does not follow a variable when the
// goroutine's stack moves (it can grow here or in the append, or be shrunk)
// and the results would go to the old stack.
//
//go:uintptrescapes
func comCall(obj uintptr, idx int, args ...uintptr) uintptr {
	r, _, _ := syscall.SyscallN(vtbl(obj)[idx], append([]uintptr{obj}, args...)...)
	return r
}

func comRelease(obj uintptr) {
	if obj != 0 {
		comCall(obj, 2)
	}
}

func coString(p uintptr) string {
	if p == 0 {
		return ""
	}
	defer pCoTaskMemFree.Call(p)
	return windows.UTF16PtrToString((*uint16)(unsafe.Pointer(p)))
}

const (
	sigdnNormalDisplay          = 0
	sigdnParentRelativeParsing  = 0x80018001
	sigdnDesktopAbsoluteParsing = 0x80028000
)

func shellItem(parsing string) (uintptr, error) {
	var item uintptr
	hr, _, _ := pSHCreateItemFromParsingName.Call(uintptr(unsafe.Pointer(utf16z(parsing))), 0, uintptr(unsafe.Pointer(&iidShellItem)), uintptr(unsafe.Pointer(&item)))
	if int32(hr) < 0 || item == 0 {
		return 0, fmt.Errorf("SHCreateItemFromParsingName(%s): 0x%x", parsing, uint32(hr))
	}
	return item, nil
}

// App is something the phone can launch.
type App struct {
	Name  string `json:"name"`
	Path  string `json:"path"`  // what ShellExecute opens
	Group string `json:"group"` // "desktop" or "apps"
}

var skipApp = []string{"uninstall", "卸载", "readme", "help", "帮助", "license", "website", "官网", "documentation"}

func enumFolder(parsing string, group string, absolutePaths bool) []App {
	var out []App
	folder, err := shellItem(parsing)
	if err != nil {
		return nil
	}
	defer comRelease(folder)
	var enum uintptr
	if hr := comCall(folder, 3, 0, uintptr(unsafe.Pointer(&bhidEnumItems)), uintptr(unsafe.Pointer(&iidEnumShellItems)), uintptr(unsafe.Pointer(&enum))); int32(hr) < 0 || enum == 0 {
		return nil
	}
	defer comRelease(enum)
	for {
		var item uintptr
		var fetched uint32
		if hr := comCall(enum, 3, 1, uintptr(unsafe.Pointer(&item)), uintptr(unsafe.Pointer(&fetched))); hr != 0 || fetched == 0 {
			break
		}
		var pName, pParse uintptr
		comCall(item, 5, sigdnNormalDisplay, uintptr(unsafe.Pointer(&pName)))
		mode := uintptr(sigdnParentRelativeParsing)
		if absolutePaths {
			mode = sigdnDesktopAbsoluteParsing
		}
		comCall(item, 5, mode, uintptr(unsafe.Pointer(&pParse)))
		name, parse := coString(pName), coString(pParse)
		comRelease(item)
		if name == "" || parse == "" {
			continue
		}
		low := strings.ToLower(name)
		skip := false
		for _, s := range skipApp {
			if strings.Contains(low, s) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		if !absolutePaths {
			parse = `shell:AppsFolder\` + parse
		} else {
			ext := strings.ToLower(parse)
			if !(strings.HasSuffix(ext, ".lnk") || strings.HasSuffix(ext, ".url") || strings.HasSuffix(ext, ".exe")) {
				continue // desktop files and folders are not apps
			}
		}
		out = append(out, App{Name: name, Path: parse, Group: group})
	}
	return out
}

// Apps lists the desktop's shortcuts and every app in Start ("All apps").
func Apps() []App {
	var out []App
	onShell(func() {
		desk := enumFolder("shell:Desktop", "desktop", true)
		pub := enumFolder("shell:Common Desktop", "desktop", true)
		apps := enumFolder("shell:AppsFolder", "apps", false)
		sort.SliceStable(desk, func(i, j int) bool { return desk[i].Name < desk[j].Name })
		sort.SliceStable(apps, func(i, j int) bool { return strings.ToLower(apps[i].Name) < strings.ToLower(apps[j].Name) })
		seen := map[string]bool{}
		for _, a := range append(append(desk, pub...), apps...) {
			key := a.Group + "|" + a.Name
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, a)
		}
	})
	return out
}

// iconImage turns BGRA pixels with an alpha channel into an image. Icons come
// three ways: premultiplied alpha (the usual case), straight alpha (a colour
// channel brighter than its alpha gives it away), or old icons with no alpha
// at all, which are opaque rather than invisible.
func iconImage(buf []byte, w, h int) image.Image {
	anyAlpha, straight := false, false
	for i := 0; i < w*h; i++ {
		a := buf[i*4+3]
		if a != 0 {
			anyAlpha = true
		}
		if buf[i*4] > a || buf[i*4+1] > a || buf[i*4+2] > a {
			straight = true
		}
	}
	if !anyAlpha || straight {
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for i := 0; i < w*h; i++ {
			img.Pix[i*4+0] = buf[i*4+2]
			img.Pix[i*4+1] = buf[i*4+1]
			img.Pix[i*4+2] = buf[i*4+0]
			img.Pix[i*4+3] = buf[i*4+3]
			if !anyAlpha {
				img.Pix[i*4+3] = 255
			}
		}
		return img
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h)) // premultiplied, like the bitmap
	for i := 0; i < w*h; i++ {
		img.Pix[i*4+0] = buf[i*4+2]
		img.Pix[i*4+1] = buf[i*4+1]
		img.Pix[i*4+2] = buf[i*4+0]
		img.Pix[i*4+3] = buf[i*4+3]
	}
	return img
}

// transparent reports whether an image has no visible pixel.
func transparent(img image.Image) bool {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a > 0x0800 {
				return false
			}
		}
	}
	return true
}

var (
	pSHGetFileInfoW = shell32.NewProc("SHGetFileInfoW")
	pDrawIconEx     = user32.NewProc("DrawIconEx")
	pDestroyIcon    = user32.NewProc("DestroyIcon")
	pCreateDIBSect  = gdi32.NewProc("CreateDIBSection")
)

type shFileInfo struct {
	HIcon         uintptr
	IIcon         int32
	DwAttributes  uint32
	SzDisplayName [260]uint16
	SzTypeName    [80]uint16
}

// iconViaFileInfo is the fallback for items the image factory cannot draw:
// the icon Explorer shows for the file, drawn with its mask for old icons.
func iconViaFileInfo(path string, size int) (image.Image, error) {
	const shgfiIcon, shgfiLargeIcon = 0x100, 0x0
	var fi shFileInfo
	if r, _, _ := pSHGetFileInfoW.Call(uintptr(unsafe.Pointer(utf16z(path))), 0, uintptr(unsafe.Pointer(&fi)), unsafe.Sizeof(fi), shgfiIcon|shgfiLargeIcon); r == 0 || fi.HIcon == 0 {
		return nil, errors.New("no file icon")
	}
	defer pDestroyIcon.Call(fi.HIcon)
	draw := func(flags uintptr) ([]byte, error) {
		bi := bitmapInfoHeader{Size: uint32(unsafe.Sizeof(bitmapInfoHeader{})), Width: int32(size), Height: -int32(size), Planes: 1, BitCount: 32}
		sdc, _, _ := pGetDC.Call(0)
		defer pReleaseDC.Call(0, sdc)
		mdc, _, _ := pCreateCompatibleDC.Call(sdc)
		defer pDeleteDC.Call(mdc)
		var bits uintptr
		hbm, _, _ := pCreateDIBSect.Call(mdc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
		if hbm == 0 || bits == 0 {
			return nil, errors.New("CreateDIBSection failed")
		}
		defer pDeleteObject.Call(hbm)
		old, _, _ := pSelectObject.Call(mdc, hbm)
		pDrawIconEx.Call(mdc, 0, 0, fi.HIcon, uintptr(size), uintptr(size), 0, 0, flags)
		pSelectObject.Call(mdc, old)
		out := make([]byte, size*size*4)
		copy(out, unsafe.Slice((*byte)(unsafe.Pointer(bits)), len(out)))
		return out, nil
	}
	const diMask, diImage, diNormal = 0x1, 0x2, 0x3
	px, err := draw(diNormal)
	if err != nil {
		return nil, err
	}
	hasAlpha := false
	for i := 3; i < len(px); i += 4 {
		if px[i] != 0 {
			hasAlpha = true
			break
		}
	}
	if !hasAlpha {
		// An old icon: the AND mask says which pixels are transparent.
		img, err := draw(diImage)
		if err != nil {
			return nil, err
		}
		mask, err := draw(diMask)
		if err != nil {
			return nil, err
		}
		for i := 0; i < size*size; i++ {
			img[i*4+3] = 255
			if mask[i*4] > 127 {
				img[i*4], img[i*4+1], img[i*4+2], img[i*4+3] = 0, 0, 0, 0
			}
		}
		px = img
	}
	return iconImage(px, size, size), nil
}

// IconPNG renders a shell item's icon (for an app path or an exe) as a
// size×size PNG with transparency.
func IconPNG(path string, size int) ([]byte, error) {
	var img image.Image
	var err error
	onShell(func() {
		img, err = factoryIcon(path, size)
		if err != nil || transparent(img) {
			if alt, e2 := iconViaFileInfo(path, size); e2 == nil {
				img, err = alt, nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if img == nil {
		return nil, errors.New("no icon") // the job panicked
	}
	// Encoded here, not on the COM thread: the next icon need not wait.
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// factoryIcon asks the shell's image factory for an item's icon. Call it on
// the COM thread.
func factoryIcon(path string, size int) (image.Image, error) {
	var img image.Image
	var err error
	func() {
		item, e := shellItem(path)
		if e != nil {
			err = e
			return
		}
		defer comRelease(item)
		var fac uintptr
		if hr := comCall(item, 0, uintptr(unsafe.Pointer(&iidShellItemImageFactory)), uintptr(unsafe.Pointer(&fac))); int32(hr) < 0 || fac == 0 {
			err = errors.New("no image factory")
			return
		}
		defer comRelease(fac)
		const siigbfIconOnly = 0x4
		sz := uint64(uint32(size)) | uint64(uint32(size))<<32 // SIZE passed by value
		var hbm uintptr
		if hr := comCall(fac, 3, uintptr(sz), siigbfIconOnly, uintptr(unsafe.Pointer(&hbm))); int32(hr) < 0 || hbm == 0 {
			err = fmt.Errorf("GetImage: 0x%x", uint32(hr))
			return
		}
		defer pDeleteObject.Call(hbm)
		img, err = bitmapImage(hbm, true)
	}()
	return img, err
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapObj struct {
	Type       int32
	Width      int32
	Height     int32
	WidthBytes int32
	Planes     uint16
	BitsPixel  uint16
	Bits       uintptr
}

// bitmapImage copies a GDI bitmap into an image. With alpha, the bitmap's
// premultiplied alpha channel is kept.
func bitmapImage(hbm uintptr, alpha bool) (image.Image, error) {
	var bo bitmapObj
	if r, _, _ := pGetObjectW.Call(hbm, unsafe.Sizeof(bo), uintptr(unsafe.Pointer(&bo))); r == 0 {
		return nil, errors.New("GetObject failed")
	}
	w, h := int(bo.Width), int(bo.Height)
	if w <= 0 || h <= 0 {
		return nil, errors.New("empty bitmap")
	}
	bi := bitmapInfoHeader{Size: uint32(unsafe.Sizeof(bitmapInfoHeader{})), Width: int32(w), Height: -int32(h), Planes: 1, BitCount: 32}
	buf := make([]byte, w*h*4)
	dc, _, _ := pGetDC.Call(0)
	defer pReleaseDC.Call(0, dc)
	if r, _, _ := pGetDIBits.Call(dc, hbm, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), 0); r == 0 {
		return nil, errors.New("GetDIBits failed")
	}
	if alpha {
		return iconImage(buf, w, h), nil
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < w*h; i++ {
		img.Pix[i*4+0] = buf[i*4+2]
		img.Pix[i*4+1] = buf[i*4+1]
		img.Pix[i*4+2] = buf[i*4+0]
		img.Pix[i*4+3] = 255
	}
	return img, nil
}

// WindowThumb captures a window (even when covered) and returns a JPEG
// scaled to maxW pixels wide. The window is drawn at its own size and
// shrunk by Windows (StretchBlt, halftone), so only the small picture is
// copied out, not the whole window (27 MB for one of 6.7 megapixels). For a
// small window it takes as long as averaging the pixels here did (12 and
// 14 ms for a terminal of one megapixel); what makes a panel of many
// windows slow is drawing them one after the other and sending the
// pictures, which the caller does several at a time and only for windows
// that changed.
func WindowThumb(id uint64, maxW int) ([]byte, error) {
	hwnd := uintptr(id)
	if v, _, _ := pIsIconic.Call(hwnd); v != 0 {
		return nil, errors.New("minimized")
	}
	var r RECT
	if ok, _, _ := pGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r))); ok == 0 {
		return nil, errors.New("no window rect")
	}
	w, h := int(r.W()), int(r.H())
	if w < 16 || h < 16 || w > 16384 || h > 16384 {
		return nil, errors.New("bad window size")
	}
	sdc, _, _ := pGetDC.Call(0)
	defer pReleaseDC.Call(0, sdc)
	mdc, _, _ := pCreateCompatibleDC.Call(sdc)
	defer pDeleteDC.Call(mdc)
	hbm, _, _ := pCreateCompatibleBitmap.Call(sdc, uintptr(w), uintptr(h))
	if hbm == 0 {
		return nil, errors.New("CreateCompatibleBitmap failed")
	}
	defer pDeleteObject.Call(hbm)
	old, _, _ := pSelectObject.Call(mdc, hbm)
	defer pSelectObject.Call(mdc, old)
	const pwRenderFullContent = 2
	pPrintWindow.Call(hwnd, mdc, pwRenderFullContent)
	dw, dh := w, h
	if w > maxW {
		dw, dh = maxW, max(h*maxW/w, 1)
	}
	small := hbm
	if dw != w {
		ddc, _, _ := pCreateCompatibleDC.Call(sdc)
		defer pDeleteDC.Call(ddc)
		sbm, _, _ := pCreateCompatibleBitmap.Call(sdc, uintptr(dw), uintptr(dh))
		if sbm == 0 {
			return nil, errors.New("CreateCompatibleBitmap failed")
		}
		defer pDeleteObject.Call(sbm)
		oldS, _, _ := pSelectObject.Call(ddc, sbm)
		const halftone, srcCopy = 4, 0x00CC0020
		pSetStretchBltMode.Call(ddc, halftone)
		pSetBrushOrgEx.Call(ddc, 0, 0, 0)
		pStretchBlt.Call(ddc, 0, 0, uintptr(dw), uintptr(dh), mdc, 0, 0, uintptr(w), uintptr(h), srcCopy)
		pSelectObject.Call(ddc, oldS)
		small = sbm
	} else {
		pSelectObject.Call(mdc, old)
	}
	img, err := bitmapImage(small, false)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 70}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// CloseWindow asks a window to close (like clicking its X).
func CloseWindow(id uint64) {
	const wmClose = 0x10
	pPostMessageW.Call(uintptr(id), wmClose, 0, 0)
}

// MinimizeWindow minimizes a window without waiting for its program
// (ErrWindowHung: it is not responding, and is left alone; see windowReady).
func MinimizeWindow(id uint64) error {
	const swMinimize = 6
	return showAsync(uintptr(id), swMinimize)
}

// WindowExePath returns the full path of the process that owns a window.
func WindowExePath(id uint64) string {
	var pid uint32
	pGetWindowThreadProcessId.Call(uintptr(id), uintptr(unsafe.Pointer(&pid)))
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return ""
	}
	return str16(buf[:n])
}
