package privacy

import _ "embed"

//go:embed docs/privacy.md
var policyMarkdown string

//go:embed docs/terms.md
var termsMarkdown string

// PolicyMarkdown returns the exact bundled revision 7 privacy policy.
func PolicyMarkdown() string { return policyMarkdown }

// TermsMarkdown returns the exact bundled revision 7 user agreement.
func TermsMarkdown() string { return termsMarkdown }
