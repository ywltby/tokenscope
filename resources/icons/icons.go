// Package icons bundles offline source icons.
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

//go:embed zcode.svg
var zcode []byte

var (
	Claude      = ui.MustParseSVG(claude)
	OpenAI      = ui.MustParseSVG(openai)
	WorkBuddy   = ui.MustParseSVG(workbuddy)
	Antigravity = ui.MustParseSVG(antigravity)
	ZCode       = ui.MustParseSVG(zcode)
)
