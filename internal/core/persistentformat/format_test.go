// internal/core/persistentformat/format_test.go
package persistentformat_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/persistentformat"
)

func TestPersistentFormatJSONKeysAndOrder(t *testing.T) {
	got := persistentformat.Current().ToJSON()
	want := `{"cache_schema":"12","history_schema":"11","parser_revision":"3","identity_revision":"1","pricing_index":"13","settings_format":"9"}`
	if got != want {
		t.Fatalf("persistent format mismatch:\n got: %s\nwant: %s", got, want)
	}
}
