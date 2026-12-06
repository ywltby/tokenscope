package tokenscope

import (
	"encoding/json"
	"os"
	"testing"
)

func TestVersionComesFromThePackagerConfig(t *testing.T) {
	data, err := os.ReadFile("mygo.json")
	if err != nil {
		t.Fatal(err)
	}
	var config struct{ Version string }
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	got, err := Version()
	if err != nil || got == "" || got != config.Version {
		t.Fatalf("version = %q, %v, packager version = %q", got, err, config.Version)
	}
	if got, err := versionFromConfig([]byte(`{"version":"0.12.0"}`)); err != nil || got != "0.12.0" {
		t.Fatalf("next version = %q, %v", got, err)
	}
	if _, err := versionFromConfig([]byte(`{"name":"tokenscope"}`)); err == nil {
		t.Fatal("a missing canonical version must not silently become a hard-coded fallback")
	}
}
