// Package icons bundles the original, offline tool logos.
package icons

import (
	_ "embed"

	"github.com/egoist/mygo/ui"
)

//go:embed claude.svg
var claude []byte

//go:embed openai.svg
var openai []byte

//go:embed workbuddy.svg
var workbuddy []byte

//go:embed antigravity.svg
var antigravity []byte

//go:embed codebuddy.svg
var codebuddy []byte

var (
	Claude      = ui.MustParseSVG(claude)
	OpenAI      = ui.MustParseSVG(openai)
	WorkBuddy   = ui.MustParseSVG(workbuddy)
	Antigravity = ui.MustParseSVG(antigravity)
	CodeBuddy   = ui.MustParseSVG(codebuddy)
)
