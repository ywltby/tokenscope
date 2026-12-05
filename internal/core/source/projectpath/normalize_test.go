package projectpath_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

func TestNormalizePinnedRustPathCases(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"C:\\a\\b", "C:/a/b"}, {"c:/a/b/", "C:/a/b"}, {"C:/a/b", "C:/a/b"},
		{"C:\\a\\b\\", "C:/a/b"}, {"C:/a//b", "C:/a/b"}, {"C:/a\\/b", "C:/a/b"},
		{"C:\\A\\b", "C:/A/b"}, {"C:\\项目\\a b\\", "C:/项目/a b"},
		{"C:\\项目\\%20a", "C:/项目/%20a"}, {"C:\\我的项目\\demo app", "C:/我的项目/demo app"},
		{"C:\\我的项目\\demo%20app", "C:/我的项目/demo%20app"},
		{"file:///C:/我的项目/demo%20app", "C:/我的项目/demo app"},
		{"file:///C:/我的项目/demo%2520app", "C:/我的项目/demo%20app"},
		{"C:\\", "C:/"}, {"c:/", "C:/"}, {"/", "/"},
		{"\\\\server\\share\\", "//server/share"}, {"//server/share/dir/", "//server/share/dir"},
		{"\\\\server\\share\\dir", "//server/share/dir"}, {"\\\\Server\\Share\\Dir", "//server/Share/Dir"},
		{"/Home/User/Proj", "/Home/User/Proj"}, {"/Home/User/a\\b", "/Home/User/a\\b"},
		{"/a//b/", "/a/b"}, {"/home/user", "/home/user"}, {"C:\\home\\user", "C:/home/user"},
		{"/tmp/alpha ", "/tmp/alpha "}, {"/tmp/alpha", "/tmp/alpha"}, {"/tmp/al pha", "/tmp/al pha"},
		{"file:///C:/a%20b/c", "C:/a b/c"}, {"file:///C:/a%2520b", "C:/a%20b"},
		{"file:///home/user/proj/", "/home/user/proj"}, {"file://server/share/dir", "//server/share/dir"},
		{"file://localhost/home/user", "/home/user"}, {"file://Server/Share/Dir", "//server/Share/Dir"},
		{"file:///c:/a", "C:/a"}, {"file:///a%2Fb", "/a/b"}, {"file:///a/b", "/a/b"},
		{"file:///a%252Fb", "/a%2Fb"}, {"/a%2Fb", "/a%2Fb"},
		{"file:///tmp/a%5C..%5Cb", "/tmp/a\\..\\b"}, {"/tmp/a\\..\\b", "/tmp/a\\..\\b"},
	} {
		if got, ok := projectpath.Normalize(tc.raw); !ok || got != tc.want {
			t.Errorf("Normalize(%q) = %q, %t; want %q", tc.raw, got, ok, tc.want)
		}
	}
	for _, raw := range []string{
		"", "   ", "a/b", "a\\b", "..\\a", "C:foo", "C:", "\\\\server", "\\\\server\\", "\\a\\b",
		"http://example.com/x", "mailto:a@b", "\\\\?\\C:\\a", "\\\\.\\pipe\\x",
		"C:\\a\\..\\b", "C:\\a\\.\\b", "/a/../b", "/a/./b", "C:/a/\x00b",
		"file:", "file:relative", "file:///C:/a%zz", "file:///C:/a%2", "file:///C:/a?q=1",
		"file:///C:/a#frag", "file:///C:/a/../b", "file:///C:/a/./b", "file:///C:/a/%2e%2e/b",
		"file:///C:/a/%2E%2E/b", "file:///server/share/../x", "file:///a%2F..%2Fb",
		"file:///C:/a%00b", "file:///C:/a%00", "file:///C:/%00", "file://server\\share\\a\\..\\b",
		"file:///C:\\a\\..\\b", "file:///C:/a%5C..%5Cb", "file://server/share/a%5C..%5Cb",
		"file://server", "file://server/share?", "file://server/share#",
		"file://user@server/Share", "file://server:80/share", "file://server/%FF",
	} {
		if got, ok := projectpath.Normalize(raw); ok {
			t.Errorf("ambiguous path %q was normalized to %q", raw, got)
		}
	}
}

func TestFileURIWHATWGHostDriveAndEncodedPathParity(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"file://Server/C:/a", "C:/a"}, {"file://server/C|", "C:/"}, {"file://server/C:", "C:/"},
		{"file://server/%43%3A/a", "//server/C:/a"}, {"file://c:/a", "C:/a"},
		{"file:/C:/a", "C:/a"}, {"file://C:\\a\\b", "C:/a/b"}, {"file:///C:/a%5Cb", "C:/a/b"},
		{"file://server/share/a%5Cb", "//server/share/a/b"}, {"file://bücher/Share", "//xn--bcher-kva/Share"},
		{"file://BÜCHER/Share", "//xn--bcher-kva/Share"}, {"file://%62%C3%BCcher/Share", "//xn--bcher-kva/Share"},
		{"file://[::ffff:192.0.2.1]/share", "//[::ffff:c000:201]/share"},
		{"file://0x7f.1/share", "//127.0.0.1/share"}, {"file://127.1/Share", "//127.0.0.1/Share"},
		{"file://server./Share", "//server./Share"}, {"file:////server/share", "/server/share"},
		{"file://///C:/foo", "C:/foo"}, {"file:///C:/x ", "C:/x"}, {"file:///C:/x%20", "C:/x "},
		{"file:/a /b", "/a /b"}, {"file:/\\server/share", "//server/share"}, {"file:/\\\\server/share", "/server/share"},
		{"file://_/share", "//_/share"}, {"file://foo!.example/share", "//foo!.example/share"},
		{"file:///C|", "/C|"}, {"file://localhost/C|", "/C|"}, {"file:/C|/t", "C:/t"},
		{"file:////c:/.\t.", "C:/"}, {"file:///C:/c:/.\t.", "C:/c:"}, {"file:///C:/c|/.\t.", "C:/c|"},
		// Plain dot segments above are rejected before URL parsing. This
		// particular raw segment is not a dot segment until WHATWG elides TAB.
		{"file:///a/.\t./b", "/b"},
	} {
		if got, ok := projectpath.Normalize(tc.raw); !ok || got != tc.want {
			t.Errorf("Normalize(%q) = %q, %t; pinned Rust %q", tc.raw, got, ok, tc.want)
		}
	}
}

func TestProjectRootTrackerUsesComponentPrefixesAndExplicitReset(t *testing.T) {
	var tracker projectpath.ProjectRootTracker
	if _, ok := tracker.Root(); ok {
		t.Fatal("zero tracker has a root")
	}
	if _, ok := tracker.CWD(); ok {
		t.Fatal("zero tracker has a cwd")
	}
	for _, tc := range []struct{ cwd, root string }{
		{"C:/test", "C:/test"}, {"C:/test/123", "C:/test"}, {"C:/test/123/456/789", "C:/test"},
		{"C:/bee", "C:/bee"}, {"C:/bee/123", "C:/bee"}, {"C:/test", "C:/test"},
		{"C:/testx", "C:/testx"}, {"C:/TESTX/a", "C:/TESTX/a"}, {"C:/", "C:/"},
		{"C:/dir", "C:/"}, {"D:/dir", "D:/dir"}, {"//server/share", "//server/share"},
		{"//server/share/dir", "//server/share"}, {"//server/sharex", "//server/sharex"},
		{"/", "/"}, {"/srv/app", "/"},
	} {
		tracker.Observe(tc.cwd)
		if got, ok := tracker.Root(); !ok || got != tc.root {
			t.Errorf("observe %q: project root = %q, %t; want %q", tc.cwd, got, ok, tc.root)
		}
		if got, ok := tracker.CWD(); !ok || got != tc.cwd {
			t.Errorf("observe %q: cwd = %q, %t", tc.cwd, got, ok)
		}
	}
	tracker.Reset()
	if _, ok := tracker.Root(); ok {
		t.Fatal("reset retained a root")
	}
	if _, ok := tracker.CWD(); ok {
		t.Fatal("reset retained cwd")
	}
	tracker.Observe("/other/start")
	if got, ok := tracker.Root(); !ok || got != "/other/start" {
		t.Fatalf("could not begin a new session after reset: %q, %t", got, ok)
	}
}
