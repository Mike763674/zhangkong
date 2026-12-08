//go:build windows

package win

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestLocalPath(t *testing.T) {
	for p, want := range map[string]bool{
		`C:\Users\a\Desktop\x.lnk`: true,
		`c:/x.exe`:                 true,
		`Z:\`:                      true,
		`C:`:                       false,
		`C:x.exe`:                  false,
		`1:\x`:                     false,
		`\\server\share\x.exe`:     false,
		`shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`: false,
		`https://example.com/`: false,
		``:                     false,
	} {
		if got := localPath(p); got != want {
			t.Errorf("localPath(%q) = %v", p, got)
		}
	}
	if !filePath(`\\server\share\x.exe`) || filePath(`shell:Desktop`) {
		t.Error("filePath takes a share's path and nothing but paths")
	}
}

func TestKnownFolderName(t *testing.T) {
	id, rest, ok := knownFolderName(`{6D809377-6AF0-444B-8957-A3773F02200E}\Vendor\App\app.exe`)
	if !ok || id != "{6D809377-6AF0-444B-8957-A3773F02200E}" || rest != `\Vendor\App\app.exe` {
		t.Errorf("knownFolderName: %q %q %v", id, rest, ok)
	}
	for _, name := range []string{
		`Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`,
		`{6D809377-6AF0-444B-8957-A3773F02200E}`,
		`{6D809377-6AF0-444B-8957-A3773F02200E}\`,
		`{6D809377-6AF0-444B-8957-A3773F02200E}x\app.exe`,
		`Chrome`,
	} {
		if _, _, ok := knownFolderName(name); ok {
			t.Errorf("knownFolderName(%q) took it", name)
		}
	}
}

// Visual Studio's template: all three levels named in a comment, the one
// that counts as invoker.
const vsManifest = `<?xml version="1.0" encoding="utf-8"?>
<assembly manifestVersion="1.0" xmlns="urn:schemas-microsoft-com:asm.v1">
  <assemblyIdentity version="1.0.0.0" name="MyApplication.app"/>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v2">
    <security>
      <requestedPrivileges xmlns="urn:schemas-microsoft-com:asm.v3">
        <!-- UAC Manifest Options
             <requestedExecutionLevel level="asInvoker" uiAccess="false" />
             <requestedExecutionLevel level="requireAdministrator" uiAccess="false" />
             <requestedExecutionLevel level="highestAvailable" uiAccess="false" />
        -->
        <requestedExecutionLevel level="asInvoker" uiAccess="false" />
      </requestedPrivileges>
    </security>
  </trustInfo>
</assembly>`

func TestManifestLevel(t *testing.T) {
	for _, c := range []struct {
		name, m, want string
	}{
		{"Visual Studio's template", vsManifest, "asInvoker"},
		{"an administrator's level commented out first", `<assembly><!-- <requestedExecutionLevel level="requireAdministrator"/> --><requestedExecutionLevel level="asInvoker"/></assembly>`, "asInvoker"},
		{"a byte order mark and a prefix", "\xEF\xBB\xBF" + `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0" xmlns:ms_asmv3="urn:schemas-microsoft-com:asm.v3">
<ms_asmv3:trustInfo><ms_asmv3:security><ms_asmv3:requestedPrivileges>
<ms_asmv3:requestedExecutionLevel level="requireAdministrator" uiAccess="false"></ms_asmv3:requestedExecutionLevel>
</ms_asmv3:requestedPrivileges></ms_asmv3:security></ms_asmv3:trustInfo></assembly>`, "requireAdministrator"},
		{"another encoding said, padding after", `<?xml version="1.0" encoding="windows-1252"?><assembly><trustInfo><security><requestedPrivileges><requestedExecutionLevel uiAccess='false' level=' highestAvailable '/></requestedPrivileges></security></trustInfo></assembly>` + "\x00\x00 ", "highestAvailable"},
		{"no run level", `<?xml version="1.0"?><assembly xmlns="urn:schemas-microsoft-com:asm.v1"><dependency/></assembly>`, ""},
		{"no level in it", `<assembly><requestedExecutionLevel uiAccess="false"/></assembly>`, ""},
		{"not XML", "MZ\x90\x00\x03", ""},
		{"nothing", "", ""},
	} {
		if got := manifestLevel([]byte(c.m)); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAdminByName(t *testing.T) {
	for level, want := range map[string]bool{"requireAdministrator": true, "highestAvailable": true, "HighestAvailable": true, "asInvoker": false, "": false} {
		if adminLevel(level) != want {
			t.Errorf("adminLevel(%q) = %v", level, !want)
		}
	}
	for _, c := range []struct {
		base, level string
		want        bool
	}{
		{"ChromeSetup.exe", "asInvoker", true},
		{"VSCodeUserSetup-x64-1.95.0.exe", "asInvoker", true},
		{"Installer.EXE", "", true},
		{"uninstall.exe", "requireAdministrator", true},
		{"update.exe", "", true},           // what Windows itself takes for an installer
		{"Update.exe", "asInvoker", false}, // Squirrel's, which starts Discord and the like
		{"notepad.exe", "", false},
		{"Code.exe", "asInvoker", false},
	} {
		if got := installer(c.level, c.base); got != c.want {
			t.Errorf("installer(%q, %q) = %v", c.level, c.base, got)
		}
	}
	// What the version resource calls it: an installer under a name of its
	// own (VirtualBox's: VBoxStub.exe), Squirrel's Update.exe as it is.
	for _, c := range []struct {
		level string
		names []string
		want  bool
	}{
		{"asInvoker", []string{"VirtualBox Installer", "VirtualBox-6.1.36-r531-Win.exe", "VirtualBox-6.1.36-r531-Win"}, true},
		{"asInvoker", []string{"Everything Setup"}, true},
		{"asInvoker", []string{"Update", "Update.exe", "Update.exe"}, false},
		{"", []string{"Update", "Update.exe"}, true},
		{"asInvoker", []string{"Visual Studio Code", "electron.exe", "Code"}, false},
		{"", nil, false},
	} {
		if got := installer(c.level, c.names...); got != c.want {
			t.Errorf("installer(%q, %q) = %v", c.level, c.names, got)
		}
	}
	for ext, want := range map[string]bool{".msi": true, ".MSI": true, ".msp": true, ".msu": true, ".exe": false, ".msc": false, "": false} {
		if installerPackage(ext) != want {
			t.Errorf("installerPackage(%q) = %v", ext, !want)
		}
	}
	for v, want := range map[string]bool{
		"~ RUNASADMIN":               true,
		"RUNASADMIN WIN7RTM":         true,
		"~ RunAsAdmin":               true,
		"~ WIN7RTM":                  false,
		"~ RUNASINVOKER":             false,
		"RUNASADMINX":                false,
		"":                           false,
		"~ HIGHDPIAWARE  RUNASADMIN": true,
	} {
		if hasLayer(v, "RUNASADMIN") != want {
			t.Errorf("hasLayer(%q) = %v", v, !want)
		}
	}
}

// What Explorer's ShellExecute returned: done; S_FALSE, its own
// ShellExecute failed or was turned down (not opened again here); an error
// that says the call never got to Explorer (opened here); any other error,
// which may come after Explorer began to open it (not opened here: that
// would make a second, elevated copy).
func TestExplorerSaid(t *testing.T) {
	const (
		sFalse                   = 1
		coEObjNotConnected       = 0x800401FD
		rpcEServerDiedDNE        = 0x80010012
		rpcSCallFailedDNE        = 0x800706BF // "failed and did not execute"
		rpcSServerUnavailable    = 0x800706BA // Explorer was gone before the call
		rpcECallRejected         = 0x80010001
		rpcEServercallRetryLater = 0x8001010A // its message filter: busy
		rpcEServercallRejected   = 0x8001010B // its message filter: not taken
		rpcEServerDied           = 0x80010007 // "the call may have executed"
		rpcSCallFailed           = 0x800706BE // the reply did not come: Explorer ended in the middle of it
		rpcEDisconnected         = 0x80010108
		eAccessDenied            = 0x80070005
		eFail                    = 0x80004005
	)
	for _, c := range []struct {
		hr        uintptr
		taken, ok bool
	}{
		{0, true, true},
		{sFalse, true, false},
		{coEObjNotConnected, false, false},
		{rpcEServerDiedDNE, false, false},
		{rpcSCallFailedDNE, false, false},
		{rpcSServerUnavailable, false, false},
		{rpcECallRejected, false, false},
		{rpcEServercallRetryLater, false, false},
		{rpcEServercallRejected, false, false},
		{rpcEServerDied, true, false},
		{rpcSCallFailed, true, false},
		{rpcEDisconnected, true, false},
		{eAccessDenied, true, false},
		{eFail, true, false},
		{0xFFFFFFFF_00000000 | rpcEServerDiedDNE, false, false}, // what lies above the 32 bits of an HRESULT does not count
		{0xFFFFFFFF_00000000, true, true},
	} {
		taken, err := explorerSaid(c.hr)
		if taken != c.taken || (err == nil) != c.ok {
			t.Errorf("explorerSaid(0x%x) = %v, %v", c.hr, taken, err)
		}
	}
}

// What is not there on a drive of the PC's own is told; elsewhere it is
// not, and what is there is not gone.
func TestGone(t *testing.T) {
	dir := t.TempDir()
	if !localPath(dir) {
		t.Skipf("the temporary folder %s is on no drive", dir)
	}
	switch windows.GetDriveType(utf16z(dir[:2] + `\`)) {
	case windows.DRIVE_UNKNOWN, windows.DRIVE_NO_ROOT_DIR, windows.DRIVE_REMOTE:
		t.Skipf("the temporary folder %s is on a network drive", dir)
	}
	f := filepath.Join(dir, "x.exe")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if gone(f) || gone(dir) {
		t.Errorf("gone(%s) for a file or folder that is there", f)
	}
	if !gone(filepath.Join(dir, "missing.exe")) || !gone(filepath.Join(dir, "missing", "x.exe")) {
		t.Error("a file that is not there is not gone")
	}
	for _, p := range []string{"", `\\server\share\x.exe`, `shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`, "https://example.com/", "x.exe"} {
		if gone(p) {
			t.Errorf("gone(%q): that cannot be told here", p)
		}
	}
}

// linkHeader is a shortcut's header (MS-SHLLINK: its size, the shell
// link's CLSID, then its flags) with flags, as a file of it starts.
func linkHeader(flags uint32) []byte {
	h := make([]byte, 0x4C)
	copy(h, []byte{0x4C, 0, 0, 0, 0x01, 0x14, 0x02, 0, 0, 0, 0, 0, 0xC0, 0, 0, 0, 0, 0, 0, 0x46})
	binary.LittleEndian.PutUint32(h[0x14:], flags)
	return h
}

// A target's ID list and link info, a relative path, a working folder, in
// Unicode: a shortcut as Windows makes one.
const plainLink = 0x9B

// "Run as administrator" is told from a shortcut's header, and only from
// one.
func TestLinkRunAs(t *testing.T) {
	if !linkRunAs(linkHeader(plainLink | sldfRunAsUser)) {
		t.Error("a shortcut set to run as administrator is not told")
	}
	if !linkRunAs(linkHeader(plainLink | sldfRunAsUser)[:0x18]) {
		t.Error("the first 0x18 bytes do not tell it")
	}
	if linkRunAs(linkHeader(plainLink)) {
		t.Error("a shortcut not set to is taken for one")
	}
	for name, change := range map[string]func(h []byte) []byte{
		"too short":           func(h []byte) []byte { return h[:0x17] },
		"another header size": func(h []byte) []byte { h[0] = 0x4D; return h },
		"another CLSID":       func(h []byte) []byte { h[4] ^= 1; return h },
		"another CLSID's end": func(h []byte) []byte { h[19] ^= 1; return h },
		"another CLSID's 3rd": func(h []byte) []byte { h[10] ^= 1; return h },
		"a program":           func(h []byte) []byte { copy(h, "MZ\x90\x00"); return h },
	} {
		if linkRunAs(change(linkHeader(plainLink | sldfRunAsUser))) {
			t.Errorf("%s: taken for a shortcut set to run as administrator", name)
		}
	}
}

// A shortcut's header is read, and only when there is one to read.
func TestReadRunAs(t *testing.T) {
	for _, c := range []struct {
		name      string
		b         []byte
		runAs, ok bool
	}{
		{"set to run as administrator", linkHeader(plainLink | sldfRunAsUser), true, true},
		{"not set to", linkHeader(plainLink), false, true},
		{"no shortcut's", []byte(strings.Repeat("x", 0x40)), false, true},
		{"too short", linkHeader(plainLink | sldfRunAsUser)[:0x17], false, false},
		{"nothing", nil, false, false},
	} {
		if runAs, ok := readRunAs(bytes.NewReader(c.b)); runAs != c.runAs || ok != c.ok {
			t.Errorf("%s: readRunAs = %v, %v", c.name, runAs, ok)
		}
	}
}

// A shortcut of Start's list is found by what it opens and the arguments
// it gives it, as an app of the list has them: one in a folder too, the
// shortcut's extension and the program's path in any case. Not one that is
// not set to run as administrator, nor one to another program, nor one
// with other arguments (of a Start menu's command prompts, all of them
// cmd.exe, only the one that is set to), nor one in a folder passed over
// (Startup), nor a file that is no shortcut. Only the shortcuts whose
// header says so are read as shortcuts.
func TestRunAsLinkTo(t *testing.T) {
	runAs, plain := linkHeader(plainLink|sldfRunAsUser), linkHeader(plainLink)
	const cmd, vcvars = `C:\Windows\System32\cmd.exe`, `/k "C:\Program Files\VS\VC\vcvars64.bat"`
	fsys := fstest.MapFS{
		"Tool.lnk":                     {Data: runAs},
		"Vendor/Other.LNK":             {Data: runAs},
		"Vendor/Plain.lnk":             {Data: plain},
		"Vendor/notes.txt":             {Data: runAs},
		"Vendor/Short.lnk":             {Data: runAs[:0x10]},
		"Vendor/NoTarget.lnk":          {Data: runAs},
		"Vendor/Unset.lnk":             {Data: runAs},
		"Folder.lnk/Inner.lnk":         {Data: runAs},
		"VS/Native Tools Prompt.lnk":   {Data: runAs},
		"System Tools/Prompt.lnk":      {Data: plain},
		"Programs/Startup/Agent.lnk":   {Data: runAs},
		"Programs/Startup Kit/Kit.lnk": {Data: runAs},
		"Vendor/Store.lnk":             {Data: runAs},
	}
	links := map[string]shortcut{
		"Tool.lnk":                     {`D:\Apps\Tool\tool.exe`, "", true},
		"Vendor/Other.LNK":             {`D:\Apps\Other\other.exe`, "", true},
		"Vendor/Plain.lnk":             {`D:\Apps\Plain\plain.exe`, "", false},
		"Vendor/Unset.lnk":             {`D:\Apps\Unset\unset.exe`, "", false}, // read, it says it is not so set after all
		"Folder.lnk/Inner.lnk":         {`D:\Apps\Inner\inner.exe`, "", true},
		"VS/Native Tools Prompt.lnk":   {cmd, vcvars, true},
		"System Tools/Prompt.lnk":      {cmd, "", false},
		"Programs/Startup/Agent.lnk":   {`D:\Apps\Agent\agent.exe`, "", true},
		"Programs/Startup Kit/Kit.lnk": {`D:\Apps\Kit\kit.exe`, "--all", true},
		"Vendor/Store.lnk":             {`D:\Apps\Store\store.exe`, `--from "4" --app "Store.exe" `, true},
	}
	reads := map[string]int{}
	read := func(name string) shortcut {
		reads[name]++
		return links[name]
	}
	skip := []string{"programs/STARTUP"}
	for _, c := range []struct {
		file, args, want string
	}{
		{`D:\Apps\Tool\tool.exe`, "", "Tool.lnk"},
		{`d:\apps\other\OTHER.EXE`, "", "Vendor/Other.LNK"},
		{`D:\Apps\Inner\inner.exe`, "", "Folder.lnk/Inner.lnk"},
		{`D:\Apps\Tool\..\Tool\tool.exe`, "", "Tool.lnk"},
		{`D:\Apps\Tool\tool.exe`, "--safe", ""},
		{`D:\Apps\Plain\plain.exe`, "", ""},
		{`D:\Apps\Unset\unset.exe`, "", ""},
		{`D:\Apps\Else\else.exe`, "", ""},
		{`D:\Apps\Tool\tool.exe.config`, "", ""},
		{`D:\Apps\Tool`, "", ""},
		// Two prompts of one shell: the one with arguments of its own is
		// set to run as administrator, the plain one, with none, is not.
		{`C:\WINDOWS\system32\cmd.exe`, vcvars, "VS/Native Tools Prompt.lnk"},
		{`C:\WINDOWS\system32\cmd.exe`, "", ""},
		{cmd, `/k "C:\Program Files\VS\VC\vcvars32.bat"`, ""},
		// White space around the arguments, which Start leaves out.
		{`D:\Apps\Store\store.exe`, `--from "4" --app "Store.exe"`, "Vendor/Store.lnk"},
		{`D:\Apps\Store\store.exe`, ` --from "4" --app "Store.exe"` + "\t", "Vendor/Store.lnk"},
		{`D:\Apps\Store\store.exe`, `--from "4"  --app "Store.exe"`, ""},
		// Startup is passed over, and nothing else.
		{`D:\Apps\Agent\agent.exe`, "", ""},
		{`D:\Apps\Kit\kit.exe`, "--all", "Programs/Startup Kit/Kit.lnk"},
		{`D:\Apps\Kit\kit.exe`, "", ""},
	} {
		if got := runAsLinkTo(fsys, skip, c.file, c.args, read); got != c.want {
			t.Errorf("runAsLinkTo(%s, %q) = %q, want %q", c.file, c.args, got, c.want)
		}
	}
	for _, name := range []string{"Vendor/Plain.lnk", "Vendor/notes.txt", "Vendor/Short.lnk", "System Tools/Prompt.lnk", "Programs/Startup/Agent.lnk"} {
		if reads[name] != 0 {
			t.Errorf("%s was read as a shortcut set to run as administrator", name)
		}
	}
	if reads["Vendor/Other.LNK"] == 0 || reads["Folder.lnk/Inner.lnk"] == 0 || reads["VS/Native Tools Prompt.lnk"] == 0 {
		t.Errorf("shortcuts set to run as administrator were not read: %v", reads)
	}
	if got := runAsLinkTo(fsys, nil, `D:\Apps\Agent\agent.exe`, "", read); got != "Programs/Startup/Agent.lnk" {
		t.Errorf("with nothing passed over, the shortcut in Startup is not found: %q", got)
	}
	if got := runAsLinkTo(fstest.MapFS{}, nil, `D:\Apps\Tool\tool.exe`, "", read); got != "" {
		t.Errorf("found in an empty folder: %q", got)
	}
}

// Of an app of Start's list, the shortcut Start says it is opened by
// decides alone, by its header; an Internet shortcut is not set to run as
// administrator. Where Start does not say, or that shortcut cannot be
// read, one that opens the same file with the same arguments is looked for
// in Start's folders: in a Start menu folder itself too, Startup passed
// over, each folder once.
func TestStartRunAsIn(t *testing.T) {
	dir := t.TempDir()
	user, common := filepath.Join(dir, "User", "Start Menu"), filepath.Join(dir, "All", "Start Menu")
	write := func(p string, b []byte) string {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	runAs, plain := linkHeader(plainLink|sldfRunAsUser), linkHeader(plainLink)
	const cmd, vcvars, tool, agent = `C:\Windows\System32\cmd.exe`, `/k vcvars64.bat`, `D:\Apps\Tool\tool.exe`, `D:\Apps\Agent\agent.exe`
	native := write(filepath.Join(common, "Programs", "VS", "Native Tools Prompt.lnk"), runAs)
	prompt := write(filepath.Join(user, "Programs", "System Tools", "Prompt.lnk"), plain)
	inMenu := write(filepath.Join(user, "Tool.lnk"), runAs)
	startup := write(filepath.Join(user, "Programs", "Startup", "Agent.lnk"), runAs)
	short := write(filepath.Join(dir, "Short.lnk"), runAs[:0x10])
	site := write(filepath.Join(user, "Programs", "Tool Site.url"), []byte("[InternetShortcut]\r\nURL=https://example.com/\r\n"))
	folderLink := filepath.Join(dir, "Folder.lnk")
	if err := os.Mkdir(folderLink, 0o700); err != nil {
		t.Fatal(err)
	}
	links := map[string]shortcut{
		native:  {cmd, vcvars, true},
		prompt:  {cmd, "", false},
		inMenu:  {tool, "", true},
		startup: {agent, "", true},
	}
	walks, reads := 0, map[string]int{}
	folders := func() (roots, skip []string) {
		walks++
		roots = outermostDirs(user, common, filepath.Join(user, "Programs"), filepath.Join(common, "Programs"))
		return roots, []string{filepath.Join(user, "Programs", "Startup"), filepath.Join(common, "Programs", "Startup")}
	}
	read := func(lnk string) shortcut {
		reads[lnk]++
		return links[lnk]
	}
	for _, c := range []struct {
		name   string
		app    startApp
		want   string
		looked bool
	}{
		{"Start's shortcut, set to", startApp{cmd, vcvars, native}, native, false},
		{"Start's shortcut, not set to, though another one alike is", startApp{cmd, vcvars, prompt}, "", false},
		{"Start's shortcut gone", startApp{cmd, vcvars, filepath.Join(user, "Gone.lnk")}, native, true},
		{"Start's shortcut too short", startApp{cmd, vcvars, short}, native, true},
		{"Start's shortcut a folder", startApp{cmd, vcvars, folderLink}, native, true},
		{"Start's shortcut an Internet shortcut", startApp{`https://example.com/`, "", site}, "", false},
		{"Start's shortcut an Internet shortcut, a shortcut alike set to", startApp{tool, "", site}, "", false},
		{"none said, by its arguments", startApp{cmd, vcvars, ""}, native, true},
		{"none said, the plain prompt", startApp{cmd, "", ""}, "", true},
		{"none said, in a Start menu folder itself", startApp{tool, "", ""}, inMenu, true},
		{"none said, in Startup", startApp{agent, "", ""}, "", true},
		{"none said, no file", startApp{"", "", ""}, "", false},
	} {
		walks, reads = 0, map[string]int{}
		if got := startRunAsIn(c.app, folders, read); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if (walks != 0) != c.looked {
			t.Errorf("%s: looked for in Start's folders %d times", c.name, walks)
		}
		if c.looked && c.want == "" && (reads[native] != 1 || reads[inMenu] != 1 || reads[startup] != 0) {
			t.Errorf("%s: shortcuts read %v, want each set to run as administrator once, none in Startup", c.name, reads)
		}
	}
}

// Start's folders are walked once each: a Programs folder in its Start
// menu folder with it, one moved elsewhere by itself. The folders passed
// over are named as the walk of one names them, in any case.
func TestStartFolders(t *testing.T) {
	user, common := `C:\Users\u\AppData\Roaming\Microsoft\Windows\Start Menu`, `C:\ProgramData\Microsoft\Windows\Start Menu`
	for _, c := range []struct {
		dirs, want []string
	}{
		{[]string{user, common, user + `\Programs`, common + `\PROGRAMS`}, []string{user, common}},
		{[]string{user, common, `D:\Moved\Programs`, common + `\Programs`}, []string{user, common, `D:\Moved\Programs`}},
		{[]string{user + `\Programs`, user}, []string{user}},
		{[]string{user, "", strings.ToUpper(user), common, common + "2"}, []string{user, common, common + "2"}},
		{[]string{"", ""}, nil},
	} {
		if got := outermostDirs(c.dirs...); !slices.Equal(got, c.want) {
			t.Errorf("outermostDirs(%q) = %q, want %q", c.dirs, got, c.want)
		}
	}
	startup := []string{user + `\Programs\Startup`, strings.ToLower(common) + `\programs\startup`, `D:\Elsewhere\Startup`, ""}
	for _, c := range []struct {
		root string
		want []string
	}{
		{user, []string{"Programs/Startup"}},
		{common, []string{"programs/startup"}},
		{common + `\`, []string{"programs/startup"}},
		{`D:\Moved\Programs`, nil},
		{user + `\Programs\Startup`, nil},
		{"", nil},
	} {
		if got := dirsIn(c.root, startup); !slices.Equal(got, c.want) {
			t.Errorf("dirsIn(%s) = %q, want %q", c.root, got, c.want)
		}
	}
}

// An ID list is taken only when it ends within the bytes read: one item or
// more, each no shorter than its size and no longer than what is left,
// then a size of 0.
func TestIsIDList(t *testing.T) {
	item := func(n int) []byte {
		b := make([]byte, n)
		binary.LittleEndian.PutUint16(b, uint16(n))
		return b
	}
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	end := []byte{0, 0}
	for _, c := range []struct {
		name string
		b    []byte
		ok   bool
	}{
		{"This PC, a drive, a file", cat(item(20), item(25), item(80), end), true},
		{"one item", cat(item(3), end), true},
		{"bytes after its end", cat(item(20), end, []byte{7, 7, 7}), true},
		{"nothing", nil, false},
		{"no item", end, false},
		{"no end", item(20), false},
		{"half an end", cat(item(20), []byte{0}), false},
		{"an item past the end", cat(item(20), item(30))[:40], false},
		{"a size of 1", cat([]byte{1, 0}, end), false},
	} {
		if isIDList(c.b) != c.ok {
			t.Errorf("%s: isIDList = %v", c.name, !c.ok)
		}
	}
}

func TestShellExecuteInfoLayout(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("laid out for 64-bit Windows")
	}
	var s shellExecuteInfo
	if n := unsafe.Sizeof(s); n != 112 {
		t.Errorf("SHELLEXECUTEINFOW is %d bytes, want 112", n)
	}
	for _, c := range []struct {
		name     string
		got, off uintptr
	}{
		{"lpVerb", unsafe.Offsetof(s.Verb), 16},
		{"nShow", unsafe.Offsetof(s.Show), 48},
		{"hInstApp", unsafe.Offsetof(s.InstApp), 56},
		{"dwHotKey", unsafe.Offsetof(s.HotKey), 88},
		{"hIcon", unsafe.Offsetof(s.IconOrMon), 96},
		{"hProcess", unsafe.Offsetof(s.Process), 104},
	} {
		if c.got != c.off {
			t.Errorf("%s at %d, want %d", c.name, c.got, c.off)
		}
	}
}

// goRun runs fn on a goroutine as onOwnThread does on a thread, a panic
// in it caught.
func goRun(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		fn()
	}()
	return done
}

// goRunClaimed is goRun for a decide that closes claimed once it has
// claimed the program: it returns only then, so that race's wait begins
// after the claim, and a goroutine that starts late (the machine busy with
// other tests) is not taken for a thread stuck before it claims.
func goRunClaimed(claimed <-chan struct{}) func(func()) <-chan struct{} {
	return func(fn func()) <-chan struct{} {
		done := goRun(fn)
		<-claimed
		return done
	}
}

// Exactly one opens the program: the thread when it claims it in time,
// else Launch itself; what the thread claimed is not waited for past the
// wait, nor done twice; and once Launch has stopped waiting for Explorer,
// the thread does not open the program here after all.
func TestRace(t *testing.T) {
	const wait = 30 * time.Millisecond
	boom := errors.New("boom")
	var heres atomic.Int32
	here := func() error { heres.Add(1); return boom }

	// Decided in time.
	r := race(5*time.Second, goRun, func(move func(from, to int32) bool) launchResult {
		if !move(routeNone, routeExplorer) {
			t.Error("the thread's claim in time was refused")
		}
		return launchResult{"by Explorer", nil}
	}, here)
	if r.how != "by Explorer" || r.err != nil || heres.Load() != 0 {
		t.Errorf("decided in time: %+v, opened here %d times", r, heres.Load())
	}

	// Not there: not opened at all, nothing claimed, and that is heard.
	r = race(5*time.Second, goRun, func(move func(from, to int32) bool) launchResult {
		return launchResult{"its shortcut's target is not there", fs.ErrNotExist}
	}, here)
	if r.err != fs.ErrNotExist || heres.Load() != 0 {
		t.Errorf("not there: %+v, opened here %d times", r, heres.Load())
	}

	// Explorer turns out not to have had it, in time: the thread opens it
	// here, by a claim of the route it holds, and not the one before.
	r = race(5*time.Second, goRun, func(move func(from, to int32) bool) launchResult {
		if !move(routeNone, routeExplorer) {
			t.Error("the thread's claim in time was refused")
		}
		if move(routeNone, routeHere) {
			t.Error("a claim from a route no longer held was granted")
		}
		if !move(routeExplorer, routeHere) {
			t.Error("falling back from Explorer in time was refused")
		}
		return launchResult{"here, as Explorer could not be asked", nil}
	}, here)
	if !strings.HasPrefix(r.how, "here, as Explorer could not be asked") || r.err != nil || heres.Load() != 0 {
		t.Errorf("fallen back in time: %+v, opened here by Launch %d times", r, heres.Load())
	}

	// Stuck before claiming it (Explorer hangs): opened here, the late
	// claim refused.
	release, late := make(chan struct{}), make(chan bool, 1)
	r = race(wait, goRun, func(move func(from, to int32) bool) launchResult {
		<-release
		late <- move(routeNone, routeExplorer)
		return launchResult{"by Explorer", nil}
	}, here)
	close(release)
	if <-late {
		t.Error("a claim after the wait was granted: it would be opened twice")
	}
	if !strings.HasPrefix(r.how, "here, as Explorer was not reached") || r.err != boom || heres.Load() != 1 {
		t.Errorf("stuck before claiming: %+v, opened here %d times", r, heres.Load())
	}
	if ByExplorer(r.how) {
		t.Errorf("stuck before claiming: %q is taken for Explorer's", r.how)
	}

	// Claimed by Explorer, which is slow to answer: not opened here, by
	// Launch nor later by the thread (the call into Explorer comes back
	// when the user ends it); claimed here and slow to open: not again.
	for _, route := range []int32{routeExplorer, routeHere} {
		hold, claimed, fellBack := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
		r = race(wait, goRunClaimed(claimed), func(move func(from, to int32) bool) launchResult {
			if !move(routeNone, route) {
				t.Errorf("claimed (%d): the thread's claim before the wait was refused", route)
			}
			close(claimed)
			<-hold
			fellBack <- route == routeExplorer && move(routeExplorer, routeHere)
			return launchResult{}
		}, here)
		close(hold)
		want := "by Explorer, which has not answered"
		if route == routeHere {
			want = "here, not done within"
		}
		if !strings.HasPrefix(r.how, want) || r.err != nil || heres.Load() != 1 {
			t.Errorf("claimed (%d), then slow: %+v, opened here %d times in all", route, r, heres.Load())
		}
		if ByExplorer(r.how) != (route == routeExplorer) {
			t.Errorf("claimed (%d), then slow: ByExplorer(%q) = %v", route, r.how, route != routeExplorer)
		}
		if <-fellBack {
			t.Errorf("claimed (%d), then slow: the thread opened it here after Launch had stopped waiting", route)
		}
	}

	// A panic on the thread is a failure, not a success.
	r = race(5*time.Second, goRun, func(move func(from, to int32) bool) launchResult {
		move(routeNone, routeHere)
		panic("no")
	}, here)
	if r.err == nil || heres.Load() != 1 {
		t.Errorf("a panic: %+v, opened here %d times in all", r, heres.Load())
	}
}

// What Launch says when it has handed the program to Explorer, and only
// then, is taken for that: whether it opened is then seen by its window
// alone.
func TestByExplorer(t *testing.T) {
	for how, want := range map[string]bool{
		byExplorer: true,
		byExplorer + ", which has not answered within 3s (it may yet open it)":  true,
		"here: regedit.exe asks to run as administrator (requireAdministrator)": false,
		"here: its shortcut in Start is set to run as administrator":            false,
		"here, not by Explorer: the desktop does not respond":                   false,
		"here, as Explorer could not be asked: 0x800706ba":                      false,
		"here, as Explorer was not reached within 3s":                           false,
		"": false,
	} {
		if ByExplorer(how) != want {
			t.Errorf("ByExplorer(%q) = %v", how, !want)
		}
	}
}

// When the thread falls back from Explorer at the moment Launch stops
// waiting, exactly one of them has its way: the program is opened here by
// the thread, and Launch says so, or not at all. The wait begins once the
// thread has claimed it for Explorer (goRunClaimed).
func TestRaceFallbackAtTheWait(t *testing.T) {
	for i := 0; i < 200; i++ {
		var heres atomic.Int32
		claimed, opened := make(chan struct{}), make(chan bool, 1)
		r := race(time.Millisecond, goRunClaimed(claimed), func(move func(from, to int32) bool) launchResult {
			if !move(routeNone, routeExplorer) {
				t.Errorf("try %d: the thread's claim before the wait was refused", i)
			}
			close(claimed)
			time.Sleep(time.Duration(i%3) * time.Millisecond) // about when the wait ends
			ok := move(routeExplorer, routeHere)
			opened <- ok
			return launchResult{"here, as Explorer could not be asked", nil}
		}, func() error { heres.Add(1); return nil })
		byThread := <-opened
		switch {
		case heres.Load() != 0:
			t.Fatalf("try %d: Launch opened it itself after the thread claimed it", i)
		case byThread && !strings.HasPrefix(r.how, "here"):
			t.Fatalf("try %d: the thread opened it here, Launch said %q", i, r.how)
		case !byThread && !strings.HasPrefix(r.how, "by Explorer, which has not answered"):
			t.Fatalf("try %d: nobody opened it, Launch said %q", i, r.how)
		}
	}
}
