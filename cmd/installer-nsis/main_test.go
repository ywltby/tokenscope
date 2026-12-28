package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

const template = `!include "MUI2.nsh"
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!include "build\installer.nsh"
`

func TestNativeLicensePlacement(t *testing.T) {
	got, err := withLicense(template, `build\installer.nsh`)
	if err != nil || got != strings.Replace(template, "!insertmacro MUI_PAGE_DIRECTORY", "!include \"build\\installer-license.nsh\"\n!insertmacro MUI_PAGE_DIRECTORY", 1) {
		t.Fatalf("%s: %v", got, err)
	}
	for _, bad := range []string{
		strings.Replace(template, "MUI_PAGE_DIRECTORY", "MUI_PAGE_LICENSE", 1),
		strings.Replace(template, "MUI_PAGE_INSTFILES", "MUI_PAGE_DIRECTORY", 1),
		strings.Replace(template, "MUI_PAGE_FINISH", "MUI_PAGE_INSTFILES", 1),
		strings.Replace(template, "installer.nsh", "other.nsh", 1),
		"!insertmacro MUI_PAGE_LICENSE\n" + template,
		template + template,
	} {
		if _, err := withLicense(bad, `build\installer.nsh`); err == nil {
			t.Fatal("accepted unexpected template", bad)
		}
	}
}

func TestOfflineText(t *testing.T) {
	const src = "# 中文\r\n\r\n**重要**\\\r\n末段 \x60a*b\x60 $5 & 1 < 2"
	if got := plainText(src); got != "中文\r\n\r\n重要\r\n末段 a*b $5 & 1 < 2" {
		t.Fatalf("got %q", got)
	}
}

func TestPrepareBundledAgreements(t *testing.T) {
	root := testutil.CheckoutRoot(t)
	dir := testutil.RecycledTempDir(t)
	nsi := filepath.Join(dir, "installer.nsi")
	hook := filepath.Join(root, "build", "installer.nsh")
	script := "\ufeffUnicode true\n" + strings.Replace(template, `build\installer.nsh`, strings.ReplaceAll(hook, "$", "$$"), 1)
	if err := os.WriteFile(nsi, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepare(root, nsi); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "agreements.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.HasPrefix(text, "\ufeffTokenScope 隐私政策\r\n") || !strings.Contains(text, "\r\nTokenScope 最终用户许可与免责协议\r\n") || strings.Count(text, "共同同意修订号：14") != 2 {
		t.Fatal("missing BOM, heading or paired revision")
	}
	for _, name := range []string{"privacy.md", "terms.md"} {
		raw, err := os.ReadFile(filepath.Join(root, "docs", name))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if !strings.Contains(text, lines[len(lines)-1]) {
			t.Fatalf("missing last paragraph of %s", name)
		}
	}
	if err := prepare(root, nsi); err == nil {
		t.Fatal("inserted license page twice")
	}
}
