package privacy

import "github.com/ywltby/tokenscope/docs"

// PolicyMarkdown returns the exact bundled revision 8 privacy policy.
func PolicyMarkdown() string { return docs.PrivacyMarkdown() }

// TermsMarkdown returns the exact bundled revision 8 user agreement.
func TermsMarkdown() string { return docs.TermsMarkdown() }
