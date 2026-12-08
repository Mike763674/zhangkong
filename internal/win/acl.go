//go:build windows

package win

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// adminOnly is the security of the host's data folder: owned by the
// Administrators group, and only SYSTEM and Administrators get in. The DACL
// is protected, so nothing comes down from C:\ProgramData, where every user
// may read, and create files in the folders made there.
const adminOnly = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

// trustedInstaller is NT SERVICE\TrustedInstaller.
const trustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

// SecureDir makes path a folder for SYSTEM and administrators only (keys,
// the phone list and the control token are kept in it), owned by the
// Administrators group. A new folder is made that way from the start, so
// nobody can put a file in it before its rights are set. One that is there
// already must be a plain folder (not a link to some other place) that
// belongs to one of those trusted with it (see trusted: SYSTEM,
// Administrators, TrustedInstaller, or the owner this process gives what it
// makes); it then gets that owner and those rights. One that belongs to
// anyone else is refused: every user may make folders in C:\ProgramData, so
// another user could have made it before the host first ran, and would stay
// its owner (who can always change its rights back), and what they put in it
// (a phones.json with their own phone, a config.json naming the program to
// run as ffmpeg) would be trusted. One with anything in it that the host
// must not trust (see checkContents) is refused as well, once the folder
// itself is made safe: whoever owns that thing could still change it.
func SecureDir(path string) error {
	// self is the owner this process would have given what it makes; from
	// here on that is the Administrators group (see ownAsAdministrators),
	// before anything is made in the folder.
	self := defaultOwner()
	_ = ownAsAdministrators() // (not an administrator: the folder is refused it below)
	sd, err := windows.SecurityDescriptorFromString(adminOnly)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	switch err := windows.CreateDirectory(p, &sa); err {
	case nil:
		return nil
	case windows.ERROR_ALREADY_EXISTS:
	default:
		// (ERROR_INVALID_OWNER: not run as administrator.)
		return fmt.Errorf("creating %s: %w", path, err)
	}
	err = secureExisting(p, path, sd, self)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) || errors.Is(err, windows.ERROR_INVALID_OWNER) {
		// Rights that leave Administrators out (of the folder or of
		// something in it): an administrator can still read who owns it
		// and take it over.
		err = withPrivileges(func() error { return secureExisting(p, path, sd, self) },
			"SeBackupPrivilege", "SeRestorePrivilege", "SeTakeOwnershipPrivilege")
	}
	return err
}

// secureExisting checks the folder that is already at path (p), gives it
// the owner and the DACL of sd, then checks what is in it (checkContents).
func secureExisting(p *uint16, path string, sd *windows.SECURITY_DESCRIPTOR, self *windows.SID) error {
	// The folder itself, not what a link there would lead to, held open
	// while it is checked and changed.
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s is not a plain folder (it is a file, or a link to somewhere else)", path)
	}
	cur, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("%s: reading its owner: %w", path, err)
	}
	owner, _, err := cur.Owner()
	if err != nil {
		return fmt.Errorf("%s: reading its owner: %w", path, err)
	}
	if !trusted(owner, self) {
		// (Not takeown /r and icacls /t: they can follow a link put in the
		// folder to wherever it leads, a system folder included, and make
		// that the Administrators group's as well.)
		return fmt.Errorf("%s belongs to %s, not to %s: another user may have made it before the host first ran, "+
			"and could still change what is in it. Move it away (rename it) and start the host again, which makes a new one "+
			"(the phones then have to be paired again); files from the old one known to be the host's can be copied into the new one while the host is stopped",
			path, accountName(owner), owners(self))
	}
	o, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	// (Inheritable entries go on to what is in the folder, as with
	// SetNamedSecurityInfo.)
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		o, nil, dacl, nil); err != nil {
		return fmt.Errorf("%s: making it the Administrators group's, for administrators only: %w", path, err)
	}
	return checkContents(path, self)
}

// checkContents goes through what is in the folder at path, and in the
// folders in it, and refuses what the host must not trust there: a link (to
// some other place), or anything that belongs to, or gives rights to,
// someone not trusted with the folder (see trusted). The folder's own owner
// and rights do not reach that far: whoever owns a file in it can still open
// it by its full path (every user may bypass traverse checks), give
// themselves rights to it again and change it. That is so when they made the
// folder and an administrator took it over since (takeown without /r leaves
// what is in it to its owners), or when they put the file there before the
// folder was made safe. It is run once only administrators can add anything
// to the folder, so nothing new comes in behind it.
func checkContents(path string, self *windows.SID) error {
	list, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return nil // (a folder in it, gone since)
	}
	if err != nil {
		return err
	}
	for _, e := range list {
		item := filepath.Join(path, e.Name())
		dir, err := checkItem(item, self)
		if err != nil {
			return err
		}
		if dir {
			if err := checkContents(item, self); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkItem checks one thing in the folder for checkContents, and says
// whether it is a folder (to be gone through as well).
func checkItem(path string, self *windows.SID) (dir bool, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	// The thing itself, not what a link would lead to, opened only to read
	// its rights (which is never in the way of anyone else's use of it).
	h, err := windows.CreateFile(p, windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err == windows.ERROR_FILE_NOT_FOUND || err == windows.ERROR_PATH_NOT_FOUND {
		return false, nil // gone since the folder was read
	}
	if err != nil {
		return false, fmt.Errorf("opening %s: %w", path, err)
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	const afresh = "or move the host's folder away (rename it) and start the host again to start afresh"
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, fmt.Errorf("%s is a link to somewhere else: the host makes none in its folder, and would use what it leads to, "+
			"which could be anyone's. Delete the link (not what it leads to), %s", path, afresh)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, fmt.Errorf("%s: reading its owner and rights: %w", path, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return false, fmt.Errorf("%s: reading its owner: %w", path, err)
	}
	// (Neither takeown nor icacls is given /r or /t: see secureExisting.)
	if !trusted(owner, self) {
		return false, fmt.Errorf("%s belongs to %s, not to %s: someone else may have put it there, and could still change it. "+
			`Delete it, %s; only if it is known to be the host's, take it over instead, as administrator: takeown /a /f "%s", then icacls "%s" /reset`,
			path, accountName(owner), owners(self), afresh, path, path)
	}
	if who := othersAllowed(sd, self); who != "" {
		return false, fmt.Errorf("%s gives rights to %s, when what is in the host's folder is for SYSTEM and administrators only. "+
			`Delete it, %s; only if it is known to be the host's, give it the folder's rights instead, as administrator: icacls "%s" /reset`,
			path, who, afresh, path)
	}
	return fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0, nil
}

// othersAllowed names whom, besides those trusted with the folder (see
// trusted), the DACL of sd gives any rights to, including rights a folder
// would give what is made in it; "" when nobody. Rights taken away do not
// matter. No DACL at all lets everyone in.
func othersAllowed(sd *windows.SECURITY_DESCRIPTOR, self *windows.SID) string {
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return "everyone (it has no rights set, which lets everyone in)"
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return "someone (its rights cannot be read)"
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)); !trusted(sid, self) {
				return accountName(sid)
			}
		default:
			return "someone (rights of a kind the host never gives)"
		}
	}
	return ""
}

// trusted reports whether sid is one of those the data folder is for, who
// may own what is in it and have rights to it: SYSTEM, the Administrators
// group, TrustedInstaller, and self, the owner this process gives what it
// makes (see defaultOwner). Nobody else can make anything theirs: a user can
// only make something their own.
func trusted(sid, self *windows.SID) bool {
	if sid == nil || !sid.IsValid() {
		return false
	}
	if sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return true
	}
	if ti, err := windows.StringToSid(trustedInstaller); err == nil && sid.Equals(ti) {
		return true
	}
	return self != nil && self.IsValid() && sid.Equals(self)
}

// owners names those trusted with the folder for a message.
func owners(self *windows.SID) string {
	if self == nil || self.IsWellKnown(windows.WinLocalSystemSid) || self.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return "SYSTEM or the Administrators group"
	}
	return "SYSTEM, the Administrators group or " + accountName(self) + ", the owner of what the host makes"
}

// defaultOwner is the owner this process gives what it makes (its token's
// default owner), or nil: the Administrators group for an administrator
// under UAC, the account itself for the built-in Administrator account (or
// with the policy "default owner: object creator", or started from a Cygwin
// or MSYS shell), until SecureDir makes it the group (ownAsAdministrators):
// what the host made before that, on a PC where it made things the
// account's, is still its own. Not the account as such:
// under UAC the same account's programs that are not run as administrator
// make things that are the account's, and what they could make before the
// host first ran must not be taken for the host's.
func defaultOwner() *windows.SID {
	t := windows.GetCurrentProcessToken()
	n := uint32(64)
	for {
		b := make([]byte, n)
		err := windows.GetTokenInformation(t, windows.TokenOwner, &b[0], n, &n)
		if err == nil {
			// TOKEN_OWNER: a pointer to the SID, which follows it in b.
			o, err := (*struct{ Owner *windows.SID })(unsafe.Pointer(&b[0])).Owner.Copy()
			if err != nil {
				return nil
			}
			return o
		}
		if err != windows.ERROR_INSUFFICIENT_BUFFER || n <= uint32(len(b)) {
			return nil
		}
	}
}

// ownAsAdministrators makes the Administrators group the owner of what this
// process makes from here on, which an administrator's token allows (the
// group is one it may name as owner). Not every program an administrator
// runs starts out that way: one started from a Cygwin or MSYS shell (Git
// Bash) makes things the account's own, as those shells set their token so
// and hand it on. The host, started by the scheduled task, makes things the
// group's and trusts nothing in its folder that is the account's: a command
// of the host's run from Git Bash left a config.json.bak there that was, and
// the host would have refused the folder at its next start, out of reach
// until someone at the PC had read why in the event log (2026-12-07). With
// this, whatever a command of the host's makes in the folder is the group's,
// wherever it was started from.
func ownAsAdministrators() error {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	return setDefaultOwner(admins)
}

// setDefaultOwner makes owner the owner of what this process makes from here
// on (its token's default owner): the account itself, or a group the token
// may name as owner.
func setDefaultOwner(owner *windows.SID) error {
	var t windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_DEFAULT, &t); err != nil {
		return err
	}
	defer t.Close()
	o := struct{ Owner *windows.SID }{owner} // TOKEN_OWNER
	err := windows.SetTokenInformation(t, windows.TokenOwner, (*byte)(unsafe.Pointer(&o)), uint32(unsafe.Sizeof(o)))
	runtime.KeepAlive(owner)
	return err
}

// accountName names a SID for a message: the account and its SID.
func accountName(sid *windows.SID) string {
	if sid == nil {
		return "nobody"
	}
	if a, d, _, err := sid.LookupAccount(""); err == nil {
		if d != "" {
			a = d + `\` + a
		}
		return a + " (" + sid.String() + ")"
	}
	return sid.String()
}

// withPrivileges runs f with the named privileges on, for this thread only:
// on a copy of the process's token, which itself stays as it is. Those the
// account does not hold stay off, and f then fails as it would without.
func withPrivileges(f func() error, names ...string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.ImpersonateSelf(windows.SecurityImpersonation); err != nil {
		return err
	}
	defer windows.RevertToSelf()
	var t windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, false, &t); err != nil {
		return err
	}
	defer t.Close()
	for _, name := range names {
		np, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return err
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		if windows.LookupPrivilegeValue(nil, np, &tp.Privileges[0].Luid) != nil {
			continue
		}
		tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		_ = windows.AdjustTokenPrivileges(t, false, &tp, 0, nil, nil)
	}
	return f()
}
