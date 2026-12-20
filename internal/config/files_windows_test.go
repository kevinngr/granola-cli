package config

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsPrivateFilesAndCredentialRotation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "granola")
	t.Setenv("GRANOLA_HOME", home)
	first := Credentials{AccessToken: "old", RefreshToken: "before"}
	second := Credentials{AccessToken: "new", RefreshToken: "after"}
	if err := SaveCredentials(first); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "credentials.json")
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{home, path} {
		sd, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := sd.DACL()
		if err != nil || dacl == nil || dacl.AceCount != 1 {
			t.Fatalf("%s DACL: %v %v", name, dacl, err)
		}
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, 0, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(user.User.Sid) {
			t.Fatal("unexpected principal on", name)
		}
	}

	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	done := make(chan error, 1)
	go func() { done <- SaveCredentials(second) }()
	// os.Open on Go 1.24 holds the destination without delete sharing.
	// Keep that handle alive across the first rename attempt.
	time.Sleep(100 * time.Millisecond)
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	var old Credentials
	if err := json.Unmarshal(raw, &old); err != nil || old != first {
		t.Fatal("open reader lost original snapshot")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal("rotation with a concurrent reader:", err)
	}
	if current, ok, err := LoadCredentials(); err != nil || !ok || current != second {
		t.Fatal("rotated session missing", err)
	}
}

func TestWindowsRejectsSharedStorage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	if err := windows.CreateDirectory(name, &sa); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRANOLA_HOME", dir)
	if err := SaveCredentials(Credentials{AccessToken: "test"}); err == nil {
		t.Fatal("accepted shared directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "credentials.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("credential file: %v", err)
	}
}
