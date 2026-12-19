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

//go:embed codebuddy.svg
var codebuddy []byte

//go:embed deepseek-harness.png
var deepSeekHarness []byte

//go:embed mimo.png
var mimo []byte

//go:embed zcode.svg
var zcode []byte

var (
	Claude          = ui.MustParseSVG(claude)
	OpenAI          = ui.MustParseSVG(openai)
	WorkBuddy       = ui.MustParseSVG(workbuddy)
	Antigravity     = ui.MustParseSVG(antigravity)
	CodeBuddy       = ui.MustParseSVG(codebuddy)
	ZCode           = ui.MustParseSVG(zcode)
	DeepSeekHarness = mustBitmap(deepSeekHarness)
	MiMo            = mustBitmap(mimo)
)

func mustBitmap(data []byte) *ui.Bitmap {
	icon, err := ui.DecodeBitmap(data)
	if err != nil {
		panic(err)
	}
	return icon
}
