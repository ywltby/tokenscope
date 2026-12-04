// Package docs supplies the same legal documents to the native app and the repository.
package docs

import (
	"embed"
	"sync"
)

//go:embed privacy.md terms.md
var legal embed.FS

var privacyMarkdown = readOnce("privacy.md")
var termsMarkdown = readOnce("terms.md")

// PrivacyMarkdown returns the canonical privacy policy.
func PrivacyMarkdown() string { return privacyMarkdown() }

// TermsMarkdown returns the canonical user agreement.
func TermsMarkdown() string { return termsMarkdown() }

func readOnce(name string) func() string {
	return sync.OnceValue(func() string {
		body, err := legal.ReadFile(name)
		if err != nil {
			panic(err) // Both fixed names must exist for go:embed to compile.
		}
		return string(body)
	})
}
