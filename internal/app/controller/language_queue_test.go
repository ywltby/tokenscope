package controller

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestQueuedLanguageWritePersistsLatestLocale(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	load := func() (settings.Settings, error) { return settings.Load(path) }
	c := NewSettingsController(SettingsDeps{Load: load, Save: func(fn func(*settings.Settings) error) error {
		once.Do(func() { close(entered); <-release })
		return settings.Update(path, fn)
	}})
	<-c.Refresh()
	first := c.SetLanguage("en")
	<-entered
	second := c.SetLanguage("zh-Hans")
	close(release)
	if first != second {
		t.Fatal("locale edits did not use the same save flight")
	}
	<-first
	written, err := load()
	if err != nil || written.Language == nil || *written.Language != "zh-CN" || c.Snapshot().Language.Value != "zh-Hans" {
		t.Fatalf("file and runtime language differ: persisted=%v runtime=%+v err=%v", written.Language, c.Snapshot().Language, err)
	}
}
