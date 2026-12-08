package e2e

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// updateEvidenceHandle rewrites only the already exclusively created file.
// It never reopens a path, so a replacement path cannot redirect the write.
func updateEvidenceHandle(f *os.File, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Truncate(int64(len(b))); err != nil {
		return err
	}
	return f.Sync()
}

func writeEvidence(dir string, v any) error {
	return writeEvidenceFile(dir, "evidence.json", v)
}

func writeEvidenceFile(dir, name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	// The runner owns a fresh output directory. The evidence file can be
	// created only once and never follows an existing symlink.
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
