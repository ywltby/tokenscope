package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
)

func writeEvidence(dir string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	// The runner owns a fresh output directory. The evidence file can be
	// created only once and never follows an existing symlink.
	f, err := os.OpenFile(filepath.Join(dir, "evidence.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	end := f.Close()
	if err != nil {
		return err
	}
	return end
}
