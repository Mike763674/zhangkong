//go:build windows

package win

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Opening programs for the phone. This program runs elevated, and what it
// opened itself ran elevated too, unlike what the user opens on the PC:
// Explorer could not drop files on it, the files it made belonged to
// Administrators, some programs warned about running as administrator.
// So where the user's own programs run unelevated (an administrator under
// UAC) Explorer is asked to open it, as a double click on the desktop
// would. It is opened here, elevated as before, when it asks to run as
// administrator (from Explorer it would have Windows ask for consent on
// the secure desktop, which the phone can neither see nor answer, and on a
// PC with no screen of its own nobody can), when Explorer cannot be asked,
// and always when LaunchElevated is set. What is not there is not opened
// at all: Explorer would say so in a message box on the PC, and the phone
// would not hear that it failed. That a program asks to run as
// administrator can only be told from what it says beforehand: one that
// starts itself again as administrator once it runs still has Windows ask
// on the secure desktop.

// LaunchElevated has Launch open everything here, with this program's
// rights, as it did before Explorer was asked to: for a PC nobody sits at,
// where a program that asks to run as administrator only once it runs
// would leave Windows waiting for consent on the secure desktop. Set it
// before the first Launch.
var LaunchElevated bool

var (
	iidDispatch            = windows.GUID{Data1: 0x00020400, Data2: 0, Data3: 0, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidShellFolderViewDual = windows.GUID{Data1: 0xE7A1AF80, Data2: 0x4D96, Data3: 0x11CF, Data4: [8]byte{0x96, 0x0C, 0x00, 0x80, 0xC7, 0xF4, 0xEE, 0x85}}
	iidShellDispatch2      = windows.GUID{Data1: 0xA4C6892C, Data2: 0x3BA9, Data3: 0x11D2, Data4: [8]byte{0x9D, 0xEA, 0x00, 0xC0, 0x4F, 0xB1, 0x61, 0x62}}
	clsidShellLink         = windows.GUID{Data1: 0x00021401, Data2: 0, Data3: 0, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidShellLinkW          = windows.GUID{Data1: 0x000214F9, Data2: 0, Data3: 0, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidPersistFile         = windows.GUID{Data1: 0x0000010B, Data2: 0, Data3: 0, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidShellLinkDataList   = windows.GUID{Data1: 0x45E2B4AE, Data2: 0xB1C3, Data3: 0x11D0, Data4: [8]byte{0xB9, 0x2F, 0x00, 0xA0, 0xC9, 0x03, 0x12, 0xE1}}
	iidShellItem2          = windows.GUID{Data1: 0x7E9FB0D3, Data2: 0x919F, Data3: 0x4307, Data4: [8]byte{0xAB, 0x2E, 0x9B, 0x18, 0x60, 0x31, 0x0C, 0x93}}

	// Properties of an app of Start's list, as propkey.h has them but for
	// BestShortcut, which it has not (see itemShortcut).
	pkeyLinkTargetParsingPath = shellPropKey{windows.GUID{Data1: 0xB9B4B3FC, Data2: 0x2B51, Data3: 0x4A42, Data4: [8]byte{0xB5, 0xD8, 0x32, 0x41, 0x46, 0xAF, 0xCF, 0x25}}, 2}
	pkeyLinkArguments         = shellPropKey{windows.GUID{Data1: 0x436F2667, Data2: 0x14E2, Data3: 0x4FEB, Data4: [8]byte{0xB3, 0x0A, 0x14, 0x6C, 0x53, 0xB5, 0xB6, 0x74}}, 100}
	pkeyBestShortcut          = shellPropKey{windows.GUID{Data1: 0x9F4C2855, Data2: 0x9F79, Data3: 0x4B39, Data4: [8]byte{0xA8, 0xD0, 0xE1, 0xD4, 0x2D, 0xE1, 0xD5, 0xF3}}, 10}

	pShellExecuteExW       = shell32.NewProc("ShellExecuteExW")
	pSHGetPathFromIDListEx = shell32.NewProc("SHGetPathFromIDListEx")
	pSysAllocString        = oleaut32.NewProc("SysAllocString")
	pPropVariantClear      = ole32.NewProc("PropVariantClear")
	pPropVariantToBuffer   = windows.NewLazySystemDLL("propsys.dll").NewProc("PropVariantToBuffer")
)

// shellPropKey is a PROPERTYKEY: the ID of a set of properties and the
// number of one in it.
type shellPropKey struct {
	fmtid windows.GUID
	pid   uint32
}

const (
	// Vtable slots: IShellView, IShellFolderViewDual, IShellDispatch2,
	// IPersistFile, IShellLinkW, IShellLinkDataList, IShellItem2.
	svGetItemObject    = 15
	sfvdGetApplication = 7
	sd2ShellExecute    = 31
	pfLoad             = 5
	slGetPath          = 3
	slGetArguments     = 10
	sldlGetFlags       = 6
	si2GetProperty     = 13
	si2GetString       = 17

	svgioBackground = 0
	sldfRunAsUser   = 0x2000

	// maxIDList is the most an ID list read from a property may weigh: a
	// file's takes some hundred bytes.
	maxIDList = 64 << 10

	// launchWait is how long Launch waits for Explorer to take a program.
	launchWait = 3 * time.Second
)

// Launch opens an app, file or shortcut as ShellExecute does: a shortcut
// with its own arguments and folder, a document with its program, a URL,
// an app of Start's list (shell:AppsFolder\…). Where the user's own
// programs run unelevated, Explorer opens it (see above) and how says who
// opened it and why; when LaunchElevated is set, and where Explorer would
// run it with this program's rights anyway, it is opened here and how is
// "".
func Launch(path string) (how string, err error) {
	// It fails without a message box on the PC, and the phone hears it.
	if gone(path) {
		return "", fs.ErrNotExist
	}
	if LaunchElevated || !elevatedOverUser() {
		return "", openHere(path)
	}
	r := race(launchWait, onOwnThread, func(move func(from, to int32) bool) launchResult {
		return launchOnThread(path, move)
	}, func() error { return openHere(path) })
	return r.how, r.err
}

// byExplorer begins what Launch says (how) when it has handed the program
// to Explorer.
const byExplorer = "by Explorer"

// ByExplorer reports whether Launch, saying how, has handed the program to
// Explorer. With no error, whether it opened is not known then: what
// Explorer's ShellExecute returns does not say, if it has returned at all
// (the program may have ended at once, or be waiting on the PC: for
// consent, on the secure desktop, or for SmartScreen). Only a window of it
// coming up tells.
func ByExplorer(how string) bool {
	return strings.HasPrefix(how, byExplorer)
}

// The ways a program is opened (see race).
const (
	routeNone      int32 = iota // not decided yet
	routeExplorer               // by Explorer
	routeHere                   // by this program, decided on the thread
	routeLate                   // by this program, as the thread had not decided in time
	routeAbandoned              // by Explorer, whose answer came too late for Launch: not opened here after all
)

type launchResult struct {
	how string
	err error
}

// race has decide open a program on a thread of its own (started by run),
// and opens it with here itself when decide has not claimed it within
// wait: finding Explorer's objects calls into Explorer, which can hang.
// Exactly one of them opens it, and only while Launch waits: decide calls
// move(from, to) just before it opens it, routeNone to the route it takes
// or, when Explorer turns out not to have had it, routeExplorer to
// routeHere, and leaves it when move says no. When Explorer has not
// answered within wait, its route is abandoned: Launch has said by then
// that Explorer may yet open the program, and the phone has heard so, so it
// is not opened here later, elevated and unseen by both (a call into an
// Explorer that hangs comes back when the user ends it). What decide does
// once it has claimed it is not waited for past wait either.
func race(wait time.Duration, run func(func()) <-chan struct{}, decide func(move func(from, to int32) bool) launchResult, here func() error) launchResult {
	var route atomic.Int32
	r := launchResult{err: errors.New("the launch failed")} // as it stays if decide panics
	done := run(func() {
		r = decide(route.CompareAndSwap)
	})
	select {
	case <-done:
		return r
	case <-time.After(wait):
	}
	if route.CompareAndSwap(routeNone, routeLate) {
		return launchResult{fmt.Sprintf("here, as Explorer was not reached within %v", wait), here()}
	}
	if route.CompareAndSwap(routeExplorer, routeAbandoned) {
		return launchResult{byExplorer + fmt.Sprintf(", which has not answered within %v (it may yet open it)", wait), nil}
	}
	return launchResult{fmt.Sprintf("here, not done within %v (it may yet open)", wait), nil}
}

// launchOnThread opens path from a thread with COM: by Explorer, unless it
// is to be opened here or not at all (see lookAt) or Explorer cannot be
// asked. move comes just before it is opened either way (see race). When
// Explorer has had it, or may have, it is not opened again here: Explorer
// may have opened it, or failed, which is also the user turning down a
// prompt it put up on the PC (see explorerSaid).
func launchOnThread(path string, move func(from, to int32) bool) launchResult {
	switch why, missing := lookAt(path); {
	case missing:
		return launchResult{why, fs.ErrNotExist}
	case why != "":
		if !move(routeNone, routeHere) {
			return launchResult{}
		}
		return launchResult{"here: " + why, shellExecute(path)}
	}
	shell, err := explorerShell()
	if err != nil {
		if !move(routeNone, routeHere) {
			return launchResult{}
		}
		return launchResult{"here, not by Explorer: " + err.Error(), shellExecute(path)}
	}
	defer comRelease(shell)
	if !move(routeNone, routeExplorer) {
		return launchResult{}
	}
	taken, err := explorerOpen(shell, path)
	if taken {
		return launchResult{byExplorer, err}
	}
	if !move(routeExplorer, routeHere) {
		return launchResult{} // too late: Launch is not waiting any more (see race)
	}
	return launchResult{"here, as Explorer could not be asked: " + err.Error(), shellExecute(path)}
}

// explorerShell returns the Shell.Application (IShellDispatch2) of the
// Explorer that shows the desktop: the desktop's view, its automation
// object, the application behind that (Raymond Chen, "How can I launch an
// unelevated process from my elevated process and vice versa?", 2013).
// Release it.
func explorerShell() (uintptr, error) {
	fv, view, err := desktopViews()
	if err != nil {
		return 0, err
	}
	comRelease(fv)
	defer comRelease(view)
	var disp uintptr
	if hr := comOut(view, svGetItemObject, svgioBackground, uintptr(unsafe.Pointer(&iidDispatch)), uintptr(unsafe.Pointer(&disp))); int32(hr) < 0 || disp == 0 {
		return 0, fmt.Errorf("the desktop's view has no automation object (0x%x)", uint32(hr))
	}
	defer comRelease(disp)
	// Asked for as IDispatch, it is a proxy with IDispatch's methods only.
	var dual uintptr
	if hr := comOut(disp, 0, uintptr(unsafe.Pointer(&iidShellFolderViewDual)), uintptr(unsafe.Pointer(&dual))); int32(hr) < 0 || dual == 0 {
		return 0, fmt.Errorf("no IShellFolderViewDual (0x%x)", uint32(hr))
	}
	defer comRelease(dual)
	var app uintptr
	if hr := comOut(dual, sfvdGetApplication, uintptr(unsafe.Pointer(&app))); int32(hr) < 0 || app == 0 {
		return 0, fmt.Errorf("no Shell.Application (0x%x)", uint32(hr))
	}
	defer comRelease(app)
	var shell uintptr
	if hr := comOut(app, 0, uintptr(unsafe.Pointer(&iidShellDispatch2)), uintptr(unsafe.Pointer(&shell))); int32(hr) < 0 || shell == 0 {
		return 0, fmt.Errorf("no IShellDispatch2 (0x%x)", uint32(hr))
	}
	return shell, nil
}

// explorerOpen has Explorer open path (IShellDispatch2::ShellExecute), and
// says what came of it as explorerSaid does.
func explorerOpen(shell uintptr, path string) (taken bool, err error) {
	file := sysString(path)
	if file == 0 {
		return false, errors.New("SysAllocString failed")
	}
	defer pSysFreeString.Call(file)
	empty, verb := sysString(""), sysString("open")
	defer pSysFreeString.Call(empty)
	defer pSysFreeString.Call(verb)
	const vtI4, vtBSTR, swShowNormal = 3, 8, 1
	// A VARIANT goes by value, which on 64-bit Windows is a pointer to a
	// copy of the caller's: one each.
	args := variant{VT: vtBSTR, Val: [2]uint64{uint64(empty)}}
	dir := args
	op := variant{VT: vtBSTR, Val: [2]uint64{uint64(verb)}}
	show := variant{VT: vtI4, Val: [2]uint64{swShowNormal}}
	return explorerSaid(comOut(shell, sd2ShellExecute, file, uintptr(unsafe.Pointer(&args)), uintptr(unsafe.Pointer(&dir)), uintptr(unsafe.Pointer(&op)), uintptr(unsafe.Pointer(&show))))
}

// explorerSaid sorts out what IShellDispatch2::ShellExecute returned: taken
// when Explorer has had the program to open, or may have, and err when it
// is not known to be open. S_FALSE is Explorer's own ShellExecute failing,
// and that is also the user turning down a prompt it put up on the PC
// (consent, SmartScreen, Open with): the program is then not opened again,
// elevated, here. Of the errors only those that say the call never reached
// Explorer (notReached) leave it to be opened here. Any other may come
// after Explorer has begun to open it (RPC_E_SERVER_DIED,
// RPC_S_CALL_FAILED: it ended, or was ended, in the middle of its
// ShellExecuteEx), and opening it here as well would make a second copy,
// an elevated one.
func explorerSaid(hr uintptr) (taken bool, err error) {
	code := uint32(hr)
	switch {
	case code == 0:
		return true, nil
	case int32(code) > 0:
		return true, errors.New("Explorer did not open it: it failed, or it was turned down on the PC")
	case notReached(code):
		return false, fmt.Errorf("0x%x", code)
	}
	return true, fmt.Errorf("Explorer may not have opened it: the call came back with 0x%x", code)
}

// notReached reports whether an error of a call into another process says
// that the call never got there, so that nothing of it was done:
// CO_E_OBJNOTCONNECTED (the object is not connected to its server),
// RPC_E_SERVER_DIED_DNE and RPC_S_CALL_FAILED_DNE (the server is gone or
// the call failed, and "did not execute"), RPC_S_SERVER_UNAVAILABLE (the
// server could not be reached: it was gone before the call), and
// RPC_E_CALL_REJECTED, RPC_E_SERVERCALL_RETRYLATER and
// RPC_E_SERVERCALL_REJECTED (the server's message filter turned the call
// down, busy or not taking it, before it was dispatched).
func notReached(hr uint32) bool {
	const (
		coEObjNotConnected       = 0x800401FD
		rpcEServerDiedDNE        = 0x80010012
		rpcSCallFailedDNE        = 0x800706BF
		rpcSServerUnavailable    = 0x800706BA
		rpcECallRejected         = 0x80010001
		rpcEServercallRetryLater = 0x8001010A
		rpcEServercallRejected   = 0x8001010B
	)
	switch hr {
	case coEObjNotConnected, rpcEServerDiedDNE, rpcSCallFailedDNE, rpcSServerUnavailable,
		rpcECallRejected, rpcEServercallRetryLater, rpcEServercallRejected:
		return true
	}
	return false
}

func sysString(s string) uintptr {
	b, _, _ := pSysAllocString.Call(uintptr(unsafe.Pointer(utf16z(s))))
	return b
}

// lookAt says why path is opened here and not by Explorer, or "" when
// Explorer is to open it: it asks to run as administrator (see adminWhy; a
// shortcut can say so too, and so can an app of Start's list by the
// shortcut Start opens it by, see startRunAs). When what it opens is not
// there (a shortcut's target, an app of Start's list) it is missing, why
// says what, and it is not opened at all: Explorer would put up a message
// box on the PC ("Problem with Shortcut", "Windows cannot find…") and the
// phone would hear nothing; opened here, the shortcut's target would be
// searched for, for seconds, before it failed. A shortcut whose target has
// moved can still be opened on the desktop the phone shows: Explorer finds
// it there. Call it on a thread with COM.
func lookAt(path string) (why string, missing bool) {
	file := path
	low := strings.ToLower(path)
	const apps = `shell:appsfolder\`
	switch {
	case strings.HasSuffix(low, ".lnk"):
		l := readLink(path)
		if l.runAs {
			return "its shortcut is set to run as administrator", false
		}
		if gone(l.target) {
			return "its shortcut's target is not there: " + l.target, true
		}
		file = l.target
	case strings.HasPrefix(low, apps):
		app, ok := appsFolderApp(path[len(apps):])
		if !ok {
			return "Start's list has no such app", true
		}
		if gone(app.file) {
			return "the app's program is not there: " + app.file, true
		}
		if lnk := startRunAs(app); lnk != "" {
			return "its shortcut in Start is set to run as administrator: " + lnk, false
		}
		file = app.file
	}
	return adminWhy(file), false
}

// startRunAs names the shortcut of Start's list (in the user's Start menu
// or everyone's) that an app of the list is opened by when that shortcut
// is set to run as administrator, or says "" when it is not. An app of the
// list is opened by its shortcut there, as from Start, that setting
// included: from Explorer, Windows would ask for consent where the phone
// cannot answer, as for such a shortcut on the desktop. Start says which
// shortcut that is (startApp.shortcut), and that one alone counts. Where
// it does not say, or that shortcut cannot be read, one that opens the
// same file with the same arguments is looked for instead: not just one
// that opens the same program, as a Start menu's command prompts mostly
// open cmd.exe, each with arguments of its own, and one set to run as
// administrator would have them all opened here. Call it on a thread with
// COM.
func startRunAs(app startApp) string {
	return startRunAsIn(app, startFolders, readLink)
}

// startRunAsIn is startRunAs with the folders of Start's list (see
// startFolders) and the reading of a shortcut by its path (see readLink)
// given.
func startRunAsIn(app startApp, folders func() (roots, skip []string), read func(lnk string) shortcut) string {
	if app.shortcut != "" {
		if runAs, ok := fileRunAs(app.shortcut); ok {
			if runAs {
				return app.shortcut
			}
			return "" // not so set, or no .lnk: an Internet shortcut (.url)
		}
	}
	if app.file == "" {
		return "" // no shortcut opens it that is known
	}
	roots, skip := folders()
	for _, dir := range roots {
		name := runAsLinkTo(os.DirFS(dir), dirsIn(dir, skip), app.file, app.args, func(name string) shortcut {
			return read(filepath.Join(dir, filepath.FromSlash(name)))
		})
		if name != "" {
			return filepath.Join(dir, filepath.FromSlash(name))
		}
	}
	return ""
}

// startFolders are the folders whose shortcuts Start lists: roots, each to
// be walked with the folders in it (the Start menu folders, the user's and
// everyone's, which hold shortcuts of their own besides their Programs
// folders, and a Programs folder that has been moved out of its Start
// menu folder), and skip, the folders in them whose shortcuts it does not
// list (the Startup folders, in the Programs folders).
func startFolders() (roots, skip []string) {
	path := func(id *windows.KNOWNFOLDERID) string {
		p, _ := windows.KnownFolderPath(id, 0) // "" when there is none
		return p
	}
	roots = outermostDirs(path(windows.FOLDERID_StartMenu), path(windows.FOLDERID_CommonStartMenu), path(windows.FOLDERID_Programs), path(windows.FOLDERID_CommonPrograms))
	skip = []string{path(windows.FOLDERID_Startup), path(windows.FOLDERID_CommonStartup)}
	return roots, skip
}

// outermostDirs is dirs without "" and without those in another of them, so
// that a folder walked with what is in it is walked once (of two that are
// the same, the first stays).
func outermostDirs(dirs ...string) []string {
	var out []string
	for i, d := range dirs {
		in := d == ""
		for j, o := range dirs {
			if rel, ok := relIn(o, d); ok && j != i && (rel != "." || j < i) {
				in = true
			}
		}
		if !in {
			out = append(out, d)
		}
	}
	return out
}

// dirsIn is those of dirs that are in root, named as fs.FS names them
// there: by their paths from root, with slashes.
func dirsIn(root string, dirs []string) []string {
	var out []string
	for _, d := range dirs {
		if rel, ok := relIn(root, d); ok && rel != "." {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out
}

// relIn reports whether p is dir or in it, and gives its path from dir
// ("." for dir). Case does not count, as in Windows' paths.
func relIn(dir, p string) (rel string, ok bool) {
	if dir == "" || p == "" {
		return "", false
	}
	rel, err := filepath.Rel(dir, p)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

// runAsLinkTo names a shortcut in fsys, or in a folder of it, that opens
// file with args and is set to run as administrator (as fsys names it), or
// says "" when none does, as read reads a shortcut (see shortcut). The
// arguments count as they are but for white space around them, which
// Start leaves out ("--from 4 " in a shortcut is "--from 4" in its app): a
// shortcut with none is one for an app with none. The folders skip (as
// fsys names them, in any case) are passed over, and so is a folder or
// file that cannot be read. Only shortcuts whose header says they are so
// set (linkRunAs) are read, which few are, so that a list of hundreds
// costs the first bytes of each file.
func runAsLinkTo(fsys fs.FS, skip []string, file, args string, read func(name string) shortcut) string {
	args = strings.TrimSpace(args)
	found := ""
	_ = fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir():
			for _, s := range skip {
				if strings.EqualFold(s, name) {
					return fs.SkipDir
				}
			}
			return nil
		case !strings.EqualFold(filepath.Ext(name), ".lnk") || !headerRunAs(fsys, name):
			return nil
		}
		if l := read(name); l.runAs && l.target != "" && strings.TrimSpace(l.args) == args && strings.EqualFold(filepath.Clean(l.target), filepath.Clean(file)) {
			found = name
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// headerRunAs reports whether the file name in fsys starts with the header
// of a shortcut that is set to run as administrator (see linkRunAs).
func headerRunAs(fsys fs.FS, name string) bool {
	f, err := fsys.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	runAs, _ := readRunAs(f)
	return runAs
}

// fileRunAs reports whether the file lnk is a shortcut set to run as
// administrator, as its header says (see linkRunAs; a file that is no
// shortcut is not), and whether that could be told: not when its first
// bytes cannot be read.
func fileRunAs(lnk string) (runAs, ok bool) {
	f, err := os.Open(lnk)
	if err != nil {
		return false, false
	}
	defer f.Close()
	return readRunAs(f)
}

// readRunAs reads a shortcut's header from r: whether it says that the
// shortcut is set to run as administrator (see linkRunAs), and whether
// there was a header to read.
func readRunAs(r io.Reader) (runAs, ok bool) {
	var h [0x18]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return false, false
	}
	return linkRunAs(h[:]), true
}

// linkRunAs reports whether a shortcut's first bytes, its header as
// MS-SHLLINK lays it out, say that it is set to run as administrator: its
// flags have RunAsUser, which is SLDF_RUNAS_USER (what readLink reads).
func linkRunAs(h []byte) bool {
	le := binary.LittleEndian
	const headerSize = 0x4C
	if len(h) < 0x18 || le.Uint32(h) != headerSize {
		return false
	}
	id := windows.GUID{Data1: le.Uint32(h[4:]), Data2: le.Uint16(h[8:]), Data3: le.Uint16(h[10:])}
	copy(id.Data4[:], h[12:20])
	return id == clsidShellLink && le.Uint32(h[0x14:])&sldfRunAsUser != 0
}

// adminWhy says why a file is opened here, elevated, or "" when it is not:
// it asks to run as administrator, or will once it runs, as far as that can
// be told. From Explorer, Windows would ask for consent where the phone
// cannot answer; here it runs elevated, as everything did before. That is a
// program, or a document's program, whose manifest asks for it or whose
// compatibility settings say so, an installer or an installer package.
func adminWhy(file string) string {
	if !filePath(file) {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(file))
	if installerPackage(ext) {
		return filepath.Base(file) + " is an installer package"
	}
	exe := file
	if ext != ".exe" { // a document: its program
		if exe = assocExe(ext); exe == "" {
			return ""
		}
	}
	base := filepath.Base(exe)
	level := exeLevel(exe)
	if adminLevel(level) {
		return fmt.Sprintf("%s asks to run as administrator (%s)", base, level)
	}
	if ext == ".exe" && (installer(level, base) || installer(level, versionNames(exe)...)) {
		return base + " is an installer"
	}
	if compatAdmin(exe) {
		return base + " is set to run as administrator (compatibility)"
	}
	return ""
}

// filePath reports whether p names a file by its path (C:\… or \\…).
func filePath(p string) bool {
	return localPath(p) || strings.HasPrefix(p, `\\`)
}

// gone reports whether p is a file on a drive of this PC's own that is not
// there. Of a network drive, or of one this program does not see (a drive
// the user maps is mapped for the user's unelevated programs alone), it
// cannot be told here: Explorer may well find it.
func gone(p string) bool {
	if !localPath(p) {
		return false
	}
	switch windows.GetDriveType(utf16z(p[:2] + `\`)) {
	case windows.DRIVE_UNKNOWN, windows.DRIVE_NO_ROOT_DIR, windows.DRIVE_REMOTE:
		return false
	}
	_, err := os.Stat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// installerPackage reports whether files of a type (".msi") install
// software: Windows Installer asks to elevate for most once they run.
func installerPackage(ext string) bool {
	switch strings.ToLower(ext) {
	case ".msi", ".msp", ".msu":
		return true
	}
	return false
}

// installer reports whether a program is an installer by its names: its
// file name, and those its version resource gives it (an installer saved
// under a name of its own still says what it is there). Windows has one
// whose manifest gives no run level elevated (installer detection:
// "setup", "install", "update"), and one that runs as the user asks for
// more once it runs as often as not, so "setup" or "install" counts
// whatever its manifest says.
func installer(level string, names ...string) bool {
	for _, n := range names {
		low := strings.ToLower(n)
		if strings.Contains(low, "setup") || strings.Contains(low, "install") || level == "" && strings.Contains(low, "update") {
			return true
		}
	}
	return false
}

// versionNames is what a program's version resource calls it: its
// description, its original and its internal name (the product's name is
// left out: a vendor may call all of a product's programs after its
// installer).
func versionNames(exe string) []string {
	size, err := windows.GetFileVersionInfoSize(exe, nil)
	if err != nil || size == 0 {
		return nil
	}
	info := make([]byte, size)
	if windows.GetFileVersionInfo(exe, 0, size, unsafe.Pointer(&info[0])) != nil {
		return nil
	}
	lang := "040904b0" // U.S. English, Unicode, when it does not say
	var p unsafe.Pointer
	var n uint32
	if windows.VerQueryValue(unsafe.Pointer(&info[0]), `\VarFileInfo\Translation`, unsafe.Pointer(&p), &n) == nil && n >= 4 {
		t := (*[2]uint16)(p)
		lang = fmt.Sprintf("%04x%04x", t[0], t[1])
	}
	var out []string
	for _, k := range []string{"FileDescription", "OriginalFilename", "InternalName"} {
		if windows.VerQueryValue(unsafe.Pointer(&info[0]), `\StringFileInfo\`+lang+`\`+k, unsafe.Pointer(&p), &n) == nil && n > 0 {
			out = append(out, windows.UTF16PtrToString((*uint16)(p)))
		}
	}
	return out
}

var pAssocQueryString = windows.NewLazySystemDLL("shlwapi.dll").NewProc("AssocQueryStringW")

// assocExe is the program that opens files of a type (".msc"), or "".
func assocExe(ext string) string {
	if ext == "" {
		return ""
	}
	const assocfNoTruncate, assocfInitIgnoreUnknown, assocstrExecutable = 0x20, 0x400, 2
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if hr, _, _ := pAssocQueryString.Call(assocfNoTruncate|assocfInitIgnoreUnknown, assocstrExecutable, uintptr(unsafe.Pointer(utf16z(ext))), uintptr(unsafe.Pointer(utf16z("open"))), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); hr != 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// shortcut is what a shortcut says (see readLink).
type shortcut struct {
	target string // the file it opens, "" when that is no file
	args   string // the arguments it gives it
	runAs  bool   // whether it is set to run as administrator
}

// readLink reads a shortcut. Its arguments are read in full, as far as
// they could be given to a program (a command line has at most 32767
// characters): GetArguments cuts them to its buffer without a word, and
// Start has them in full (System.Link.Arguments, see appsFolderApp).
func readLink(lnk string) (l shortcut) {
	const clsctxInprocServer, stgmRead = 1, 0
	var sl uintptr
	if hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellLink)), 0, clsctxInprocServer, uintptr(unsafe.Pointer(&iidShellLinkW)), uintptr(unsafe.Pointer(&sl))); int32(hr) < 0 || sl == 0 {
		return shortcut{}
	}
	defer comRelease(sl)
	var pf uintptr
	if hr := comOut(sl, 0, uintptr(unsafe.Pointer(&iidPersistFile)), uintptr(unsafe.Pointer(&pf))); int32(hr) < 0 || pf == 0 {
		return shortcut{}
	}
	defer comRelease(pf)
	if hr := comOut(pf, pfLoad, uintptr(unsafe.Pointer(utf16z(lnk))), stgmRead); int32(hr) < 0 {
		return shortcut{}
	}
	buf := make([]uint16, 1024)
	if hr := comOut(sl, slGetPath, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0); hr == 0 {
		l.target = windows.UTF16ToString(buf)
	}
	args := make([]uint16, windows.MAX_LONG_PATH)
	if hr := comOut(sl, slGetArguments, uintptr(unsafe.Pointer(&args[0])), uintptr(len(args))); int32(hr) >= 0 {
		l.args = windows.UTF16ToString(args)
	}
	var dl uintptr
	if hr := comOut(sl, 0, uintptr(unsafe.Pointer(&iidShellLinkDataList)), uintptr(unsafe.Pointer(&dl))); int32(hr) >= 0 && dl != 0 {
		var flags uint32
		if hr := comOut(dl, sldlGetFlags, uintptr(unsafe.Pointer(&flags))); int32(hr) >= 0 {
			l.runAs = flags&sldfRunAsUser != 0
		}
		comRelease(dl)
	}
	return l
}

// startApp is what lookAt reads of an app of Start's list (see
// appsFolderApp).
type startApp struct {
	file     string // the file it opens, "" when that is no file or cannot be told
	args     string // the arguments its shortcut gives it
	shortcut string // the shortcut Start opens it by, "" when Start does not say
}

// appsFolderApp reads an app of Start's list (see startApp), and reports
// whether the list has it (not when it has gone since the phone's list was
// made: Explorer would say it cannot find it). A desktop program with no
// app ID of its own is named there by its path, with a known folder's ID
// in place of that folder ({6D809377-6AF0-444B-8957-A3773F02200E}\Vendor\App\app.exe
// is in Program Files); one with an app ID has its shortcut's target among
// its properties. Call it on a thread with COM.
func appsFolderApp(name string) (app startApp, ok bool) {
	var item uintptr
	if hr, _, _ := pSHCreateItemFromParsingName.Call(uintptr(unsafe.Pointer(utf16z(`shell:AppsFolder\`+name))), 0, uintptr(unsafe.Pointer(&iidShellItem2)), uintptr(unsafe.Pointer(&item))); int32(hr) < 0 || item == 0 {
		return startApp{}, false
	}
	defer comRelease(item)
	app.args = itemString(item, &pkeyLinkArguments) // "" for one named by its path
	app.shortcut = itemShortcut(item)
	id, rest, isPath := knownFolderName(name)
	switch {
	case localPath(name):
		app.file = name
	case isPath:
		if g, err := windows.GUIDFromString(id); err == nil {
			if dir, err := windows.KnownFolderPath((*windows.KNOWNFOLDERID)(&g), 0); err == nil {
				app.file = dir + rest
			}
		}
	default:
		app.file = itemString(item, &pkeyLinkTargetParsingPath)
	}
	return app, true
}

// itemString is a property of a shell item (an IShellItem2) as a string,
// "" when it has none.
func itemString(item uintptr, key *shellPropKey) string {
	var p uintptr
	if hr := comOut(item, si2GetString, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&p))); int32(hr) < 0 {
		return ""
	}
	return coString(p)
}

// itemShortcut is the shortcut Start opens an app of its list by, or ""
// when it does not say: System.AppUserModel.BestShortcut, the shortcut's
// ID list. Of the shortcuts that make one app (one app ID: say one in the
// user's Start menu and one in everyone's, at the same place in both), it
// is the one whose target and arguments the app has. That property is not
// in the SDK's propkey.h, but Windows knows it by that name, and on
// Windows 11 (build 26200) every app of Start's list that opens a file had
// it: a .lnk in a Start menu folder, or a .url for a web page. Where it is
// missing, startRunAs looks for the shortcut.
func itemShortcut(item uintptr) string {
	var v variant // a PROPVARIANT, laid out as a VARIANT is
	hr := comOut(item, si2GetProperty, uintptr(unsafe.Pointer(&pkeyBestShortcut)), uintptr(unsafe.Pointer(&v)))
	// A vector of bytes (VT_VECTOR|VT_UI1): their count, then where they
	// are, which PropVariantClear frees. They are copied out first.
	const vtVectorUI1 = 0x1011
	var ids []byte
	if n := uint32(v.Val[0]); int32(hr) >= 0 && v.VT == vtVectorUI1 && n > 0 && n <= maxIDList {
		ids = make([]byte, n)
		if hr, _, _ := pPropVariantToBuffer.Call(uintptr(unsafe.Pointer(&v)), uintptr(unsafe.Pointer(&ids[0])), uintptr(n)); int32(hr) < 0 {
			ids = nil
		}
	}
	pPropVariantClear.Call(uintptr(unsafe.Pointer(&v)))
	if !isIDList(ids) {
		return ""
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	if ok, _, _ := pSHGetPathFromIDListEx.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0); ok == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// isIDList reports whether b holds an ID list (an ITEMIDLIST, which
// SHGetPathFromIDListEx reads) that ends within it: one item or more, each
// with its size first (two bytes that count themselves), then a size of 0.
func isIDList(b []byte) bool {
	items := 0
	for i := 0; i+2 <= len(b); items++ {
		n := int(binary.LittleEndian.Uint16(b[i:]))
		if n == 0 {
			return items > 0
		}
		if n < 2 || n > len(b)-i {
			return false
		}
		i += n
	}
	return false
}

// knownFolderName splits "{known folder ID}\rest"; rest keeps its "\".
func knownFolderName(name string) (id, rest string, ok bool) {
	if len(name) < 40 || name[0] != '{' || name[37] != '}' || name[38] != '\\' {
		return "", "", false
	}
	return name[:38], name[38:], true
}

// exeLevel is the run level a program's manifest asks for ("" for none).
func exeLevel(exe string) string {
	h, err := windows.LoadLibraryEx(exe, 0, windows.LOAD_LIBRARY_AS_DATAFILE|windows.LOAD_LIBRARY_AS_IMAGE_RESOURCE)
	if err != nil {
		return ""
	}
	defer windows.FreeLibrary(h)
	res, err := windows.FindResource(h, windows.CREATEPROCESS_MANIFEST_RESOURCE_ID, windows.RT_MANIFEST)
	if err != nil {
		return ""
	}
	data, err := windows.LoadResourceData(h, res)
	if err != nil {
		return ""
	}
	return manifestLevel(data) // before the library goes: data is in it
}

// manifestLevel is the run level an application manifest asks for:
// asInvoker, highestAvailable or requireAdministrator ("" when it does not
// say). Comments do not count: Visual Studio's template names all three in
// one.
func manifestLevel(m []byte) string {
	d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(m, []byte("\xEF\xBB\xBF"))))
	// What it says of its encoding aside, what is looked for is ASCII.
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	for {
		t, err := d.Token()
		if err != nil {
			return ""
		}
		if e, ok := t.(xml.StartElement); ok && e.Name.Local == "requestedExecutionLevel" {
			for _, a := range e.Attr {
				if a.Name.Local == "level" {
					return strings.TrimSpace(a.Value)
				}
			}
		}
	}
}

// adminLevel reports whether a run level has an administrator's program
// run elevated (highestAvailable does for an administrator).
func adminLevel(level string) bool {
	return strings.EqualFold(level, "requireAdministrator") || strings.EqualFold(level, "highestAvailable")
}

// compatAdmin reports whether "Run this program as an administrator" is
// ticked in a program's compatibility settings.
func compatAdmin(exe string) bool {
	const layers = `Software\Microsoft\Windows NT\CurrentVersion\AppCompatFlags\Layers`
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		k, err := registry.OpenKey(root, layers, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := k.GetStringValue(exe)
		k.Close()
		if err == nil && hasLayer(v, "RUNASADMIN") {
			return true
		}
	}
	return false
}

// hasLayer reports whether a compatibility setting ("~ RUNASADMIN
// WIN7RTM") holds a layer.
func hasLayer(v, layer string) bool {
	for _, f := range strings.Fields(v) {
		if strings.EqualFold(f, layer) {
			return true
		}
	}
	return false
}

// shellExecuteInfo is SHELLEXECUTEINFOW (112 bytes on 64-bit Windows).
type shellExecuteInfo struct {
	Size      uint32
	Mask      uint32
	Hwnd      uintptr
	Verb      *uint16
	File      *uint16
	Params    *uint16
	Dir       *uint16
	Show      int32
	InstApp   uintptr
	IDList    uintptr
	Class     *uint16
	KeyClass  uintptr
	HotKey    uint32
	IconOrMon uintptr
	Process   uintptr
}

// shellExecute opens path from this program, with its rights. It waits
// for whatever ShellExecute would finish later (the thread it runs on ends
// right after), and puts up no message box on the PC: the phone hears that
// it failed.
func shellExecute(path string) error {
	const seeMaskNoAsync, seeMaskFlagNoUI, swShowNormal = 0x100, 0x400, 1
	sei := shellExecuteInfo{Mask: seeMaskNoAsync | seeMaskFlagNoUI, Verb: utf16z("open"), File: utf16z(path), Show: swShowNormal}
	sei.Size = uint32(unsafe.Sizeof(sei))
	if ok, _, e := pShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei))); ok == 0 {
		return fmt.Errorf("ShellExecuteEx: %w", lastErr(e))
	}
	return nil
}

// openHere opens path from this program, on a thread of its own.
func openHere(path string) error {
	err := errors.New("the launch failed") // as it stays if it panics
	<-onOwnThread(func() { err = shellExecute(path) })
	return err
}

// onOwnThread runs fn on a thread of its own, in a single-threaded COM
// apartment as ShellExecute wants it, and returns at once; the channel is
// closed when fn is done, and the thread ends. Opening a program can take
// a while, and Explorer can hang: neither holds up the COM thread's work.
// The thread's stack starts small and grows as fn goes deeper: see comOut.
func onOwnThread(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }() // as on the COM thread
		runtime.LockOSThread()           // and not unlocked: the thread ends with this
		const coinitApartmentThreaded, coinitDisableOLE1DDE = 0x2, 0x4
		if hr, _, _ := pCoInitializeEx.Call(0, coinitApartmentThreaded|coinitDisableOLE1DDE); int32(hr) >= 0 {
			defer windows.CoUninitialize()
		}
		fn()
	}()
	return done
}

// comOut is comCall for a call that is handed Go memory: an out parameter,
// a buffer, a VARIANT. Converted in its own argument list,
// comOut(obj, i, uintptr(unsafe.Pointer(&x))), x is put on the heap by
// //go:uintptrescapes, where it does not move, and kept alive until the
// call returns. On the stack x could move between the conversion and the
// call: the stack is copied elsewhere when it grows, as a call in between
// may need it to (comCall's own allocation, say), most readily on a thread
// just started, as Launch's are, and the call would then read and write
// where x was.
//
//go:uintptrescapes
func comOut(obj uintptr, idx int, args ...uintptr) uintptr {
	return comCall(obj, idx, args...)
}

// elevatedOverUser reports whether this program runs elevated while the
// user's own programs, Explorer among them, do not: its token is the full
// one of an administrator's pair under UAC. The built-in Administrator's,
// or anyone's with UAC off, is no pair: Explorer has the same rights.
func elevatedOverUser() bool {
	const tokenElevationTypeFull = 2
	var typ, n uint32
	err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenElevationType, (*byte)(unsafe.Pointer(&typ)), uint32(unsafe.Sizeof(typ)), &n)
	return err == nil && typ == tokenElevationTypeFull
}

// localPath reports whether p is a path on a drive (C:\…).
func localPath(p string) bool {
	if len(p) < 3 || p[1] != ':' || (p[2] != '\\' && p[2] != '/') {
		return false
	}
	c := p[0] | 0x20
	return c >= 'a' && c <= 'z'
}
