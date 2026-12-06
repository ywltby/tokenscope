package logging_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/logging"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestLoggingReadOnlyWindowsDirectoryContinuesStartup(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "logs")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// The read-only file attribute on a Windows directory does not deny
	// adding files. Set a deny ACE on only this synthetic directory instead.
	desc, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := desc.DACL()
	if err != nil {
		t.Fatal(err)
	}
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	deny, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.FILE_WRITE_DATA, // FILE_ADD_FILE for a directory
		AccessMode:        windows.DENY_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
		},
	}}, dacl)
	if err != nil {
		t.Fatal(err)
	}
	set := func(acl *windows.ACL) error {
		return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	}
	if err := set(deny); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := set(dacl); err != nil {
			t.Errorf("restore fixture ACL: %v", err)
		}
	})
	probe, err := os.OpenFile(filepath.Join(dir, "write-probe"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if probe != nil {
		probe.Close()
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("test prerequisite: adding a file must be denied, got %v", err)
	}

	var stderr bytes.Buffer
	log := new(logging.Initializer).InitIn("read-only", root, logging.Options{Stderr: &stderr, LookupEnv: ignoreEnv})
	if log.Status.State != "stderr" || log.Status.Message == nil {
		t.Fatalf("disabled log directory blocked stderr fallback: %+v", log.Status)
	}
	log.Logger.Info("STARTUP-CONTINUED")
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	items, err := os.ReadDir(dir)
	if err != nil || len(items) != 0 || !strings.Contains(stderr.String(), "STARTUP-CONTINUED") {
		t.Fatalf("read-only logging touched directory or blocked startup: items=%v, err=%v, stderr=%s", items, err, &stderr)
	}
}
