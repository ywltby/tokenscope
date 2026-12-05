package privacy

import "github.com/ywltby/tokenscope/docs"

// PolicyMarkdown returns the exact bundled revision 7 privacy policy.
func PolicyMarkdown() string { return docs.PrivacyMarkdown() }

// TermsMarkdown returns the exact bundled revision 7 user agreement.
func TermsMarkdown() string { return docs.TermsMarkdown() }
