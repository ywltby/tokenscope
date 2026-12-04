//go:build windows && !acceptance

package autostart

import (
	"bytes"
	"errors"
	"maps"
	"testing"
)

const (
	fixtureExe    = `C:\TokenScope Go\tokenscope.exe`
	legacyValue   = "TokenScope"
	currentValue  = "io.github.ywltby.tokenscope"
	nativeCommand = `"C:\TokenScope Go\tokenscope.exe" --mygo-opened-at-login`
)

type memoryStartup struct {
	commands map[string]string
	approval map[string][]byte
	writeErr error
}

func (m *memoryStartup) readRun(name string) (string, bool, error) {
	value, ok := m.commands[name]
	return value, ok, nil
}

func (m *memoryStartup) writeRun(name, command string) error {
	if m.writeErr != nil {
		return m.writeErr
	}
	m.commands[name] = command
	return nil
}

func (m *memoryStartup) removeRun(name string) error {
	delete(m.commands, name)
	return nil
}

func (m *memoryStartup) readApproval(name string) ([]byte, error) {
	return bytes.Clone(m.approval[name]), nil
}

func (m *memoryStartup) writeApproval(name string, state []byte) error {
	if state == nil {
		delete(m.approval, name)
		return nil
	}
	m.approval[name] = bytes.Clone(state)
	return nil
}

func fixtureManager(t *testing.T, startup *memoryStartup) *Manager {
	t.Helper()
	backend, err := newWindowsBackend(fixtureExe, startup)
	if err != nil {
		t.Fatal(err)
	}
	return &Manager{backend: backend}
}

func checkStatus(t *testing.T, manager *Manager, want bool) {
	t.Helper()
	if got, err := manager.Status(); got != want || err != nil {
		t.Fatalf("status = %v, %v; want %v, nil", got, err, want)
	}
}

func TestMigrateLegacyWindowsRegistration(t *testing.T) {
	for _, tc := range []struct {
		name, command string
	}{
		{"tauri", `C:\Program Files\TokenScope\tokenscope.exe `},
		{"quoted", `"C:\User Apps\TokenScope\TOKENSCOPE.EXE" `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unrelated := `"C:\Tools\other.exe"`
			registry := &memoryStartup{
				commands: map[string]string{legacyValue: tc.command, "Other": unrelated},
				approval: make(map[string][]byte),
			}
			manager := fixtureManager(t, registry)
			checkStatus(t, manager, true)
			for range 2 {
				if err := manager.Migrate(); err != nil {
					t.Fatal(err)
				}
				checkStatus(t, manager, true)
			}
			if want := map[string]string{currentValue: nativeCommand, "Other": unrelated}; !maps.Equal(registry.commands, want) {
				t.Fatalf("registry = %q; want %q", registry.commands, want)
			}
		})
	}
}

func TestMigrateWindowsPreservesTaskManagerOptOut(t *testing.T) {
	disabled := []byte{3, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}
	registry := &memoryStartup{
		commands: map[string]string{legacyValue: `C:\Old\tokenscope.exe `},
		approval: map[string][]byte{legacyValue: disabled},
	}
	manager := fixtureManager(t, registry)
	checkStatus(t, manager, false)
	if err := manager.Migrate(); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, manager, false)
	if registry.commands[currentValue] != nativeCommand || !bytes.Equal(registry.approval[currentValue], disabled) {
		t.Fatalf("native registration lost disabled approval: %+v", registry)
	}
}

func TestMigrateWindowsKeepsLegacyOnReplacementFailure(t *testing.T) {
	legacy := `C:\Old\tokenscope.exe `
	errWrite := errors.New("injected registry write error")
	registry := &memoryStartup{
		commands: map[string]string{legacyValue: legacy},
		approval: make(map[string][]byte),
		writeErr: errWrite,
	}
	manager := fixtureManager(t, registry)
	if err := manager.Migrate(); !errors.Is(err, errWrite) {
		t.Fatalf("migration returned %v; want %v", err, errWrite)
	}
	if want := map[string]string{legacyValue: legacy}; !maps.Equal(registry.commands, want) {
		t.Fatalf("failed migration changed registry: %q", registry.commands)
	}
	checkStatus(t, manager, true)
}

func TestMigrateWindowsKeepsExistingNativePreference(t *testing.T) {
	disabled := []byte{3, 0, 0, 0, 1}
	registry := &memoryStartup{
		commands: map[string]string{legacyValue: `C:\Old\tokenscope.exe `, currentValue: nativeCommand},
		approval: map[string][]byte{currentValue: disabled},
	}
	manager := fixtureManager(t, registry)
	if err := manager.Migrate(); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, manager, false)
	if want := map[string]string{currentValue: nativeCommand}; !maps.Equal(registry.commands, want) ||
		!bytes.Equal(registry.approval[currentValue], disabled) {
		t.Fatalf("existing native preference changed: %+v", registry)
	}
}

func TestWindowsSetOwnsOnlyTokenScopeValues(t *testing.T) {
	unrelated := `"C:\Tools\other.exe"`
	registry := &memoryStartup{
		commands: map[string]string{"Other": unrelated},
		approval: map[string][]byte{currentValue: {3, 0, 0, 0}},
	}
	manager := fixtureManager(t, registry)
	checkStatus(t, manager, false)
	if err := manager.Set(true); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, manager, true)
	if registry.commands[currentValue] != nativeCommand {
		t.Fatalf("native login command = %q; want %q", registry.commands[currentValue], nativeCommand)
	}
	if err := manager.Set(false); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, manager, false)
	if want := map[string]string{"Other": unrelated}; !maps.Equal(registry.commands, want) {
		t.Fatalf("disabling changed unrelated registration: %q", registry.commands)
	}
}

func TestMigrateWindowsLeavesUnrecognizedLegacyCommand(t *testing.T) {
	foreign := `C:\Tools\not-tokenscope.exe`
	registry := &memoryStartup{
		commands: map[string]string{legacyValue: foreign},
		approval: make(map[string][]byte),
	}
	manager := fixtureManager(t, registry)
	if err := manager.Migrate(); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, manager, false)
	if want := map[string]string{legacyValue: foreign}; !maps.Equal(registry.commands, want) {
		t.Fatalf("foreign registration changed: %q", registry.commands)
	}
}
