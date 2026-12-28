// Command installer-nsis adds one page to MyGo's generated, temporary
// installer.nsi. The regular installerInclude hook runs after all MUI pages.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

func withLicense(script, hook string) (string, error) {
	const directory = "!insertmacro MUI_PAGE_DIRECTORY"
	include := `!include "` + strings.ReplaceAll(hook, "$", "$$") + `"`
	rest := script
	for _, marker := range []string{
		`!include "MUI2.nsh"`, directory, "!insertmacro MUI_PAGE_INSTFILES", "!insertmacro MUI_PAGE_FINISH",
		"!insertmacro MUI_UNPAGE_CONFIRM", "!insertmacro MUI_UNPAGE_INSTFILES", include,
	} {
		var found bool
		_, rest, found = strings.Cut(rest, marker+"\n")
		if !found || strings.Count(script, marker) != 1 {
			return "", fmt.Errorf("unexpected MyGo installer template at %s", marker)
		}
	}
	if strings.Contains(script, "MUI_PAGE_LICENSE") || strings.Contains(script, "installer-license.nsh\"") ||
		strings.Count(script, "!insertmacro MUI_PAGE_") != 3 {
		return "", errors.New("unexpected MyGo installer pages")
	}
	page := strings.TrimSuffix(include, `installer.nsh"`) + `installer-license.nsh"`
	return strings.Replace(script, directory, page+"\n"+directory, 1), nil
}

// Plain, non-clickable text for the native RichEdit control. Keep public
// addresses and labels, but drop relative links between the two documents.
func plainText(src string) string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = regexp.MustCompile(`(?m)^#{1,6} `).ReplaceAllString(src, "")
	src = regexp.MustCompile(`\[([^\]]+)\]\((?:privacy|terms)\.md\)`).ReplaceAllString(src, "$1")
	src = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)]+)\)`).ReplaceAllString(src, "$1（$2）")
	return strings.NewReplacer("\\\n", "\r\n", "\n", "\r\n", "**", "", "\x60", "").Replace(strings.TrimSpace(src))
}

func prepare(root, nsi string) error {
	if !filepath.IsAbs(root) || !filepath.IsAbs(nsi) || filepath.Base(nsi) != "installer.nsi" {
		return errors.New("expected MyGo installer.nsi")
	}
	raw, err := os.ReadFile(nsi)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(raw), "\ufeffUnicode true") || !utf8.Valid(raw) {
		return errors.New("expected UTF-8 MyGo template with BOM")
	}
	script, err := withLicense(strings.ReplaceAll(string(raw), "\r\n", "\n"), filepath.Join(root, "build", "installer.nsh"))
	if err != nil {
		return err
	}
	var documents []string
	for _, name := range []string{"privacy.md", "terms.md"} {
		data, err := os.ReadFile(filepath.Join(root, "docs", name))
		if err != nil {
			return err
		}
		if !utf8.Valid(data) || !strings.HasPrefix(string(data), "# TokenScope ") || strings.ContainsRune(string(data), 0) {
			return fmt.Errorf("invalid agreement %s", name)
		}
		documents = append(documents, plainText(string(data)))
	}
	// NSIS detects UTF-8 from the BOM independently of the host code page.
	text := "\ufeff" + strings.Join(documents, "\r\n\r\n\r\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(nsi), "agreements.txt"), []byte(text), 0600); err != nil {
		return err
	}
	return os.WriteFile(nsi, []byte(script), 0600)
}

func run() error {
	compiler := os.Getenv("TS_MAKENSIS")
	if len(os.Args) != 3 || os.Args[1] != "-V2" || !filepath.IsAbs(compiler) {
		return errors.New("use scripts/build_installer.ps1")
	}
	if err := prepare(os.Getenv("TS_BUILD_ROOT"), os.Args[2]); err != nil {
		return err
	}
	// The project include is UTF-8 even on non-Chinese Windows hosts.
	cmd := exec.Command(compiler, "-INPUTCHARSET", "UTF8", os.Args[1], os.Args[2])
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
