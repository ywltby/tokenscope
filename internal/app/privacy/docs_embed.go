package privacy

import "github.com/ywltby/tokenscope/docs"

// PolicyMarkdown returns the exact bundled privacy policy.
func PolicyMarkdown() string { return docs.PrivacyMarkdown() }

// TermsMarkdown returns the exact bundled user agreement.
func TermsMarkdown() string { return docs.TermsMarkdown() }
