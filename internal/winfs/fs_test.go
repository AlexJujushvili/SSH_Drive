//go:build windows

package winfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"

	"github.com/winfsp/cgofuse/fuse"
)

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"":            "/",
		"/":           "/",
		"foo":         "/foo",
		`foo\bar.txt`: "/foo/bar.txt",
		"/a/../b":     "/b",
		"/a//b/":      "/a/b",
	}
	for in, want := range cases {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRemotePath(t *testing.T) {
	fsys := &FileSystem{root: "/home/ubuntu"}
	cases := map[string]string{
		"/":          "/home/ubuntu",
		"/docs/a.md": "/home/ubuntu/docs/a.md",
		`docs\a.md`:  "/home/ubuntu/docs/a.md",
		// ".." is cleaned at the FUSE root, so it cannot escape the mount.
		"/../../etc": "/home/ubuntu/etc",
	}
	for in, want := range cases {
		if got := fsys.remotePath(in); got != want {
			t.Errorf("remotePath(%q) = %q, want %q", in, got, want)
		}
	}

	root := &FileSystem{root: "/"}
	if got := root.remotePath("/x"); got != "/x" {
		t.Errorf("root=/ remotePath(/x) = %q", got)
	}
}

func TestErrnoMapping(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{fs.ErrNotExist, -fuse.ENOENT},
		{fmt.Errorf("stat: %w", fs.ErrPermission), -fuse.EACCES},
		{errors.New("open: No such file or directory"), -fuse.ENOENT},
		{errors.New("rename: File exists"), -fuse.EEXIST},
		{errors.New("open: Is a directory"), -fuse.EISDIR},
		{errors.New("unlink: Directory not empty"), -fuse.ENOTEMPTY},
		{errors.New("write: No space left on device"), -fuse.ENOSPC},
		{nil, 0},
	}
	for _, c := range cases {
		if got := errno(c.err); got != c.want {
			t.Errorf("errno(%v) = %d, want %d", c.err, got, c.want)
		}
	}
}

func TestSanitizeVolumeName(t *testing.T) {
	if got := sanitizeVolumeName("ubuntu@141.147.61.240"); got == "" {
		t.Fatal("expected a label")
	}
	if got := sanitizeVolumeName(`a/b:c`); got != "a_b_c" {
		t.Fatalf("sanitizeVolumeName = %q", got)
	}
	long := sanitizeVolumeName("0123456789012345678901234567890123456789")
	if len([]rune(long)) > 32 {
		t.Fatalf("label too long: %q", long)
	}
}

func TestFlagsFromFuse(t *testing.T) {
	// The SFTP layer takes os.* flags; the FUSE access mode and the
	// create/truncate bits must survive the translation.
	got := flagsFromFuse(fuse.O_RDWR | fuse.O_CREAT | fuse.O_TRUNC | fuse.O_APPEND)
	want := os.O_RDWR | os.O_CREATE | os.O_TRUNC | os.O_APPEND
	if got != want {
		t.Fatalf("flagsFromFuse = %#o, want %#o", got, want)
	}
	if got := flagsFromFuse(fuse.O_RDONLY); got != os.O_RDONLY {
		t.Fatalf("flagsFromFuse(O_RDONLY) = %#o, want %#o", got, os.O_RDONLY)
	}
}

func TestServeCached(t *testing.T) {
	data := []byte("0123456789")
	buff := make([]byte, 4)
	if n := serveCached(buff, data, 3); n != 4 || string(buff) != "3456" {
		t.Fatalf("mid-file serve = %d %q", n, buff)
	}
	if n := serveCached(buff, data, 9); n != 1 || buff[0] != '9' {
		t.Fatalf("tail serve = %d %q", n, buff[:1])
	}
	if n := serveCached(buff, data, 10); n != 0 {
		t.Fatalf("EOF serve = %d, want 0", n)
	}
	if n := serveCached(buff, data, 100); n != 0 {
		t.Fatalf("past-EOF serve = %d, want 0", n)
	}
	if n := serveCached(buff, data, -1); n >= 0 {
		t.Fatalf("negative offset = %d, want errno", n)
	}
}

func TestFormatBytes(t *testing.T) {
	cases := map[int64]string{
		0:                "0 B",
		946:              "946 B",
		1024:             "1.0 KiB",
		1536:             "1.5 KiB",
		1048576:          "1.0 MiB",
		3 << 30:          "3.0 GiB",
		(int64(1) << 40): "1.0 TiB",
	}
	for in, want := range cases {
		if got := FormatBytes(in); got != want {
			t.Errorf("FormatBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestStatCacheKeysAreSeparate(t *testing.T) {
	if statCacheKey("l:", "/a/b.txt") == statCacheKey("s:", "/a/b.txt") {
		t.Fatal("lstat and stat share a cache key")
	}
	if got := statCacheKey("l:", `a\b.txt`); got != "l:/a/b.txt" {
		t.Fatalf("key = %q", got)
	}
}
