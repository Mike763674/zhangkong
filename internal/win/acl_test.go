//go:build windows

package win

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func sidOf(t *testing.T, s string) *windows.SID {
	t.Helper()
	v, err := windows.StringToSid(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestTrusted(t *testing.T) {
	someone := sidOf(t, "S-1-5-21-1111111111-2222222222-3333333333-1001")
	admin := sidOf(t, "S-1-5-21-1111111111-2222222222-3333333333-500")
	admins := sidOf(t, "S-1-5-32-544")
	for _, c := range []struct {
		name      string
		sid, self *windows.SID
		want      bool
	}{
		{"SYSTEM", sidOf(t, "S-1-5-18"), nil, true},
		{"Administrators", admins, nil, true},
		{"TrustedInstaller", sidOf(t, trustedInstaller), nil, true},
		{"Users", sidOf(t, "S-1-5-32-545"), admin, false},
		{"another user", someone, admin, false},
		{"the owner of what the host makes (the built-in Administrator account)", admin, admin, true},
		// Under UAC the host makes things the Administrators group's, and
		// the account's own programs not run as administrator make them the
		// account's: such a thing is not the host's.
		{"the account, when the host makes things the Administrators group's", someone, admins, false},
		{"nobody", nil, admin, false},
	} {
		if got := trusted(c.sid, c.self); got != c.want {
			t.Errorf("%s: trusted %v, want %v", c.name, got, c.want)
		}
	}
	if o := defaultOwner(); o == nil || !o.IsValid() {
		t.Error("no default owner for what this process makes")
	}
}

// Whom a DACL lets in besides those trusted with the folder.
func TestOthersAllowed(t *testing.T) {
	const admin = "S-1-5-21-1111111111-2222222222-3333333333-500"
	self := sidOf(t, admin)
	for _, c := range []struct {
		sddl, want string // want: "" for nobody, else part of the answer
	}{
		{"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", ""},
		{"O:BAD:(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;;FA;;;" + admin + ")", ""},
		{"O:BAD:(D;;FA;;;BU)(A;;FA;;;BA)", ""}, // rights taken away
		{"O:BAD:", ""},                         // nobody gets in
		{"O:BAD:(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;;FR;;;BU)", "S-1-5-32-545"},
		{"O:BAD:(A;OICIIO;FA;;;WD)(A;ID;FA;;;BA)", "S-1-1-0"}, // only for what is made in it
		{"O:BAD:NO_ACCESS_CONTROL", "everyone"},
		{"O:BA", "everyone"}, // no DACL at all
	} {
		sd, err := windows.SecurityDescriptorFromString(c.sddl)
		if err != nil {
			t.Fatalf("%s: %v", c.sddl, err)
		}
		got := othersAllowed(sd, self)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.sddl, got, c.want)
		}
	}
}

// sddl is a file's owner and DACL as text.
func sddl(t *testing.T, path string) (owner, aces string, protected bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	o, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	ctl, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	s := sd.String()
	if i := strings.Index(s, "("); i >= 0 {
		aces = s[i:]
	}
	return o.String(), aces, ctl&windows.SE_DACL_PROTECTED != 0
}

// What a command of the host's makes in the folder is the Administrators
// group's even when the process started out making things the account's own,
// as one started from Git Bash does: the host, which makes things the
// group's, then still takes the folder. (2026-12-07: a config.json.bak made
// by such a command was the account's, and the host would have refused the
// folder at its next start.) Only folders under the test's own temporary
// folder are made or changed.
func TestSecureDirOwnsAsAdministrators(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an administrator (the folder is made for the Administrators group)")
	}
	const admins = "S-1-5-32-544"
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	account := u.User.Sid
	// asFromGitBash: what this process makes is the account's from here on.
	asFromGitBash := func() {
		t.Helper()
		if err := setDefaultOwner(account); err != nil {
			t.Fatal(err)
		}
		if o := defaultOwner(); o == nil || !o.Equals(account) {
			t.Fatalf("the default owner is %v, not the account %v", o, account)
		}
	}
	t.Cleanup(func() { _ = ownAsAdministrators() })
	tmp := t.TempDir()
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The folder is not there yet (the command is the first thing run), and
	// it is there already (as at any other time).
	for _, name := range []string{"first", "later"} {
		dir := filepath.Join(tmp, name)
		if name == "later" {
			if err := SecureDir(dir); err != nil {
				t.Fatal(err)
			}
		}
		asFromGitBash()
		if err := SecureDir(dir); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		bak := filepath.Join(dir, "config.json.bak")
		write(bak)
		if owner, _, _ := sddl(t, bak); owner != admins {
			t.Errorf("%s: what the command made belongs to %s, not to the Administrators group", name, owner)
		}
		// The host at its next start: it makes things the group's from the
		// beginning, and trusts nothing that is the account's.
		if o := defaultOwner(); o == nil || o.String() != admins {
			t.Fatalf("%s: the default owner after SecureDir is %v", name, o)
		}
		if err := SecureDir(dir); err != nil {
			t.Errorf("%s: the host refuses the folder after the command: %v", name, err)
		}
	}

	// What is the account's without having come from a command of the
	// host's (made before the folder was safe, or by a program that does not
	// go through SecureDir) is refused as it was, where the host makes
	// things the group's.
	dir := filepath.Join(tmp, "planted")
	if err := SecureDir(dir); err != nil {
		t.Fatal(err)
	}
	asFromGitBash()
	planted := filepath.Join(dir, "phones.json")
	write(planted)
	if err := ownAsAdministrators(); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := sddl(t, planted); owner != account.String() {
		t.Fatalf("the planted file belongs to %s, not to the account", owner)
	}
	if err := SecureDir(dir); err == nil || !strings.Contains(err.Error(), planted+" belongs to") {
		t.Errorf("a phones.json that is the account's, with the host making things the group's: %v", err)
	}
}

// Only folders under the test's own temporary folder are made or changed.
func TestSecureDir(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an administrator (the folder is made for the Administrators group)")
	}
	const want = "(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	check := func(dir string) {
		t.Helper()
		owner, aces, protected := sddl(t, dir)
		if owner != "S-1-5-32-544" || aces != want || !protected {
			t.Errorf("%s: owner %s, DACL %s (protected %v); want the Administrators group, %s, protected", filepath.Base(dir), owner, aces, protected, want)
		}
	}
	tmp := t.TempDir()

	fresh := filepath.Join(tmp, "fresh")
	if err := SecureDir(fresh); err != nil {
		t.Fatal(err)
	}
	check(fresh)
	if err := SecureDir(fresh); err != nil { // as at every start
		t.Fatal(err)
	}
	check(fresh)

	// Made as an earlier host did: owned by the owner this process gives
	// what it makes, with what was inherited, and so is what is in it.
	old := filepath.Join(tmp, "old")
	if err := os.MkdirAll(filepath.Join(old, "icons"), 0o700); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(old, "host.log")
	icon := filepath.Join(old, "icons", "0123456789abcdef0123.png")
	for _, f := range []string{inside, icon} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := SecureDir(old); err != nil {
		t.Fatal(err)
	}
	check(old)
	for _, f := range []string{inside, icon} {
		if _, aces, _ := sddl(t, f); aces != "(A;ID;FA;;;SY)(A;ID;FA;;;BA)" {
			t.Errorf("%s, already in the folder, kept other rights: %s", filepath.Base(f), aces)
		}
	}

	// Made by another user before the host first ran.
	theirs := filepath.Join(tmp, "theirs")
	if err := os.Mkdir(theirs, 0o700); err != nil {
		t.Fatal(err)
	}
	users := sidOf(t, "S-1-5-32-545")
	setOwner := func(path string, owner *windows.SID) error {
		return withPrivileges(func() error {
			return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, owner, nil, nil, nil)
		}, "SeRestorePrivilege")
	}
	if err := setOwner(theirs, users); err != nil {
		t.Skipf("cannot give a folder another owner here: %v", err)
	}
	ownerBefore, acesBefore, _ := sddl(t, theirs)
	if err := SecureDir(theirs); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Errorf("a folder of BUILTIN\\Users: %v", err)
	}
	if owner, aces, _ := sddl(t, theirs); owner != ownerBefore || aces != acesBefore {
		t.Errorf("the refused folder was changed: owner %s, DACL %s", owner, aces)
	}

	// A file of theirs in a folder that is the host's (one that was taken
	// over with takeown /a without /r, or a file put there before the
	// folder was made safe): refused, and left theirs; the folder itself is
	// made safe all the same.
	planted := filepath.Join(tmp, "planted")
	if err := os.Mkdir(planted, 0o700); err != nil {
		t.Fatal(err)
	}
	phones := filepath.Join(planted, "phones.json")
	if err := os.WriteFile(phones, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setOwner(phones, users); err != nil {
		t.Fatal(err)
	}
	if err := SecureDir(planted); err == nil || !strings.Contains(err.Error(), phones+" belongs to") {
		t.Errorf("a phones.json of BUILTIN\\Users: %v", err)
	}
	if owner, _, _ := sddl(t, phones); owner != "S-1-5-32-545" {
		t.Errorf("the refused file was taken over: owner %s", owner)
	}
	check(planted)

	// A file of the host's, in a folder in it, that gives rights to others
	// besides what it has from the folder.
	granted := filepath.Join(tmp, "granted")
	png := filepath.Join(granted, "icons", "0123456789abcdef0123.png")
	if err := os.MkdirAll(filepath.Dir(png), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(png, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	extra, err := windows.SecurityDescriptorFromString("D:(A;;FA;;;BU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := extra.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(png, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if err := SecureDir(granted); err == nil || !strings.Contains(err.Error(), png+" gives rights to") || !strings.Contains(err.Error(), "S-1-5-32-545") {
		t.Errorf("a file that lets BUILTIN\\Users in: %v", err)
	}

	// Not a folder.
	file := filepath.Join(tmp, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SecureDir(file); err == nil {
		t.Error("a file was taken for the folder")
	}

	// A link to another folder: refused, and the folder it leads to is
	// left as it was.
	target := filepath.Join(tmp, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Logf("no symbolic link here (%v): skipped", err)
		return
	}
	ownerBefore, acesBefore, _ = sddl(t, target)
	if err := SecureDir(link); err == nil {
		t.Error("a link to a folder was taken for the folder")
	}
	if owner, aces, _ := sddl(t, target); owner != ownerBefore || aces != acesBefore {
		t.Errorf("the folder a link leads to was changed: owner %s, DACL %s", owner, aces)
	}

	// A link in the folder, to a file somewhere else: refused, and the
	// file it leads to is left as it was.
	elsewhere := filepath.Join(tmp, "elsewhere.json")
	if err := os.WriteFile(elsewhere, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(tmp, "linked")
	if err := os.Mkdir(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(linked, "config.json")
	if err := os.Symlink(elsewhere, inner); err != nil {
		t.Fatal(err)
	}
	ownerBefore, acesBefore, _ = sddl(t, elsewhere)
	if err := SecureDir(linked); err == nil || !strings.Contains(err.Error(), inner+" is a link") {
		t.Errorf("a link in the folder: %v", err)
	}
	if owner, aces, _ := sddl(t, elsewhere); owner != ownerBefore || aces != acesBefore {
		t.Errorf("the file a link in the folder leads to was changed: owner %s, DACL %s", owner, aces)
	}
}
