//go:build windows

package syncsecret

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// The file's own access list must be protected: one inherited from the folder
// would widen with the folder if that were loosened later.
func TestSecrets_FileACLIsProtected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sync")
	if err := Save(dir, testSecrets("A"), nil); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(filepath.Join(dir, fileName),
		windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if got := sd.String(); !strings.HasPrefix(got, "D:P") {
		t.Fatalf("the access list is inherited: %s", got)
	}
}

// The new file has that list before it holds a key: until the rename it is only
// a temporary one, and nothing would protect it later if a kill left it there.
func TestSecrets_TempFileACLIsProtected(t *testing.T) {
	tmp, err := writeTemp(filepath.Join(t.TempDir(), fileName), []byte("CANARY"))
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(tmp, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if got := sd.String(); !strings.HasPrefix(got, "D:P") {
		t.Fatalf("the access list is inherited: %s", got)
	}
}
