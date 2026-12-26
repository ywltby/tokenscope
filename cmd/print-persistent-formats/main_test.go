package main

import (
	"bytes"
	"testing"
)

func TestPersistentFormatOutput(t *testing.T) {
	var w bytes.Buffer
	if err := run(&w); err != nil {
		t.Fatal(err)
	}
	const want = `{"cache_schema":"12","history_schema":"12","parser_revision":"3","identity_revision":"1","pricing_index":"13","settings_format":"9"}` + "\n"
	if w.String() != want {
		t.Fatalf("output differs: %q", w.String())
	}
}
