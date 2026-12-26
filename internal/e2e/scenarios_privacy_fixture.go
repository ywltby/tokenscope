package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/fnv"
	"io"
	"io/fs"
	"math/bits"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	sqlite "github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func privacyConsentFixture(revision int, closeAction string) []byte {
	var b strings.Builder
	if revision > 0 {
		fmt.Fprintf(&b, "privacy_policy_accepted = true\nprivacy_policy_revision = %d\n", revision)
		if revision >= 3 {
			fmt.Fprintf(&b, "user_agreement_accepted = true\nuser_agreement_revision = %d\n", revision)
		}
	}
	if closeAction != "" {
		fmt.Fprintf(&b, "close_action = %q\n", closeAction)
	}
	// Leave auto-sync at its product default in denial scenarios. The
	// fixture's pricing listener, proxy, and trace independently see I/O.
	return []byte(b.String())
}

func verifyPrivacyConsentBytes(raw []byte, revision int) error {
	if !utf8.Valid(raw) {
		return errors.New("consent is not valid UTF-8")
	}
	var doc map[string]any
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return fmt.Errorf("invalid consent TOML: %w", err)
	}
	if doc["privacy_policy_accepted"] != true || doc["privacy_policy_revision"] != int64(revision) {
		return fmt.Errorf("expected accepted privacy revision %d", revision)
	}
	if revision < 3 {
		if _, accepted := doc["user_agreement_accepted"]; accepted {
			return errors.New("old privacy-only fixture contains an agreement decision")
		}
		if _, versioned := doc["user_agreement_revision"]; versioned {
			return errors.New("old privacy-only fixture contains an agreement revision")
		}
	} else if doc["user_agreement_accepted"] != true || doc["user_agreement_revision"] != int64(revision) {
		return fmt.Errorf("expected accepted agreement revision %d", revision)
	}
	return nil
}

func privacyWrite(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	return errors.Join(err, f.Close())
}

func privacyRequireFreshSQLite(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		p := path + suffix
		switch _, err := os.Lstat(p); {
		case err == nil:
			return fmt.Errorf("%s: %w", p, fs.ErrExist)
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
	}
	return nil
}

type privacyFileMark struct {
	Size    int64
	ModTime time.Time
	Mode    fs.FileMode
	Digest  string
	DXBC    bool
}

func privacyFingerprint(root string, ignore ...string) (map[string]privacyFileMark, error) {
	items := map[string]privacyFileMark{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == root {
			return nil
		}
		if err != nil {
			return err
		}
		if slices.ContainsFunc(ignore, func(p string) bool { return strings.EqualFold(path, p) }) {
			return nil
		}
		meta, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if privacyIsReparse(meta) {
			return fmt.Errorf("refusing to fingerprint reparse point %s", path)
		}
		if d.IsDir() {
			items[filepath.ToSlash(rel)] = privacyFileMark{Mode: meta.Mode()}
			return nil
		}
		if !meta.Mode().IsRegular() {
			return fmt.Errorf("refusing to fingerprint non-regular path %s", path)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		r := bufio.NewReader(f)
		header, _ := r.Peek(32)
		dxbc := len(header) >= 32 && string(header[:4]) == "DXBC" &&
			int64(binary.LittleEndian.Uint32(header[24:])) == meta.Size()
		h := sha256.New()
		n, err := io.Copy(h, r)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		if n != meta.Size() {
			return fmt.Errorf("file changed during fingerprint: %s", path)
		}
		items[filepath.ToSlash(rel)] = privacyFileMark{
			Size: meta.Size(), ModTime: meta.ModTime(), Mode: meta.Mode(),
			Digest: hex.EncodeToString(h.Sum(nil)), DXBC: dxbc,
		}
		return nil
	})
	return items, err
}

func privacyChanged(before, after map[string]privacyFileMark) []string {
	var changed []string
	for k, a := range before {
		if b, ok := after[k]; !ok || a != b {
			changed = append(changed, k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			changed = append(changed, k)
		}
	}
	slices.Sort(changed)
	return changed
}

func privacySnapshot(c *Case) (map[string]privacyFileMark, error) {
	out := map[string]privacyFileMark{}
	var endpoints []string
	for _, session := range c.sessions {
		endpoints = append(endpoints, session.Endpoint)
	}
	// Catch stray files or empty directories even outside known business
	// paths. The driver's socket and recognized nonbusiness GPU cache
	// entries are the only exceptions.
	for name, path := range map[string]string{"root": c.Root, "profile": c.Profile} {
		rows, err := privacyFingerprint(path, endpoints...)
		if err != nil {
			return nil, err
		}
		for nameRel, meta := range rows {
			if name == "root" && privacyFrameworkArtifact(nameRel, meta) {
				continue
			}
			out[name+"/"+nameRel] = meta
		}
	}
	return out, nil
}

func privacyFrameworkArtifact(relative string, mark privacyFileMark) bool {
	// App startup isolates MyGo's own D3D shader cache here before any
	// business initialization. Exempt only that renderer's known directory
	// nodes and complete, hash-named DXBC files, never the whole subtree.
	const dir = "framework/MyGo/ShaderCache"
	switch relative {
	case "framework", "framework/MyGo", dir:
		return mark.Mode.IsDir()
	}
	name, ok := strings.CutPrefix(relative, dir+"/")
	if !ok || !mark.Mode.IsRegular() || !mark.DXBC {
		return false
	}
	digest, ok := strings.CutSuffix(name, ".dxbc")
	if !ok || len(digest) != sha256.Size*2 || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

type privacyTraceEntry struct {
	Seq           uint64 `json:"seq"`
	Elapsed       uint64 `json:"monotonic_ms"`
	Event         string `json:"event"`
	Path          string `json:"path,omitempty"`
	Origin        string `json:"origin,omitempty"`
	Entry         string `json:"entry,omitempty"`
	Agent         string `json:"agent,omitempty"`
	Projection    string `json:"projection,omitempty"`
	Component     string `json:"component,omitempty"`
	Detail        string `json:"detail,omitempty"`
	SettingsBytes string `json:"settings_bytes_hex,omitempty"`
	SettingsHash  struct {
		Algorithm string `json:"algorithm"`
		Value     string `json:"value"`
	} `json:"settings_hash,omitempty"`
}

func readPrivacyTrace(c *Case) ([]privacyTraceEntry, error) {
	root := c.Root
	raw, err := readFixtureFile(c.Ctx, filepath.Join(root, "acceptance-trace.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) || len(raw) > 0 && raw[len(raw)-1] != '\n' {
		return nil, errors.New("acceptance trace is not complete UTF-8 JSONL")
	}
	var entries []privacyTraceEntry
	var elapsed uint64
	for line := range bytes.SplitSeq(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'}) {
		if len(raw) == 0 {
			break
		}
		var e privacyTraceEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("trace line %d: %w", len(entries)+1, err)
		}
		if e.Seq != uint64(len(entries)+1) || e.Elapsed < elapsed || e.Event == "" {
			return nil, fmt.Errorf("invalid trace ordering or missing event at line %d", len(entries)+1)
		}
		elapsed = e.Elapsed
		if e.Path != "" {
			rel, err := filepath.Rel(root, e.Path)
			if !filepath.IsAbs(e.Path) || err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("trace records out-of-fixture path for %s", e.Event)
			}
		}
		entries = append(entries, e)
	}
	return entries, nil
}

func verifyPrivacyTraceOrder(entries []privacyTraceEntry, path string, preapproved bool) error {
	var writes, saved, inits, historyReads, sourceReads int
	var writeSeq, savedSeq, initSeq uint64
	for _, e := range entries {
		switch e.Event {
		case "settings_write":
			if e.Origin == "privacy_consent" {
				writes++
				writeSeq = e.Seq
				if !strings.EqualFold(e.Path, path) {
					return errors.New("consent write targeted the wrong settings file")
				}
			} else if initSeq == 0 {
				return fmt.Errorf("unexpected settings write %s before initialization", e.Origin)
			}
		case "consent_saved":
			saved++
			savedSeq = e.Seq
			if !strings.EqualFold(e.Path, path) {
				return errors.New("saved consent proof targeted the wrong file")
			}
			raw, err := hex.DecodeString(e.SettingsBytes)
			if err != nil {
				return fmt.Errorf("consent receipt bytes: %w", err)
			}
			if err := verifyPrivacyConsentBytes(raw, int(settings.PrivacyPolicyRevision)); err != nil {
				return err
			}
			h := fnv.New64a()
			_, _ = h.Write(raw)
			if e.SettingsHash.Algorithm != "fnv1a64" || e.SettingsHash.Value != fmt.Sprintf("%016x", h.Sum64()) {
				return errors.New("saved settings fingerprint does not match the consent byte receipt")
			}
		case "business_init":
			inits++
			initSeq = e.Seq
		case "history_open", "source_root_read":
			if e.Event == "history_open" {
				historyReads++
			} else {
				sourceReads++
			}
			if initSeq == 0 {
				return fmt.Errorf("%s precedes business initialization", e.Event)
			}
		case "source_file_read", "collect_round_start", "ccs_open", "pricing_fetch", "autostart_read", "autostart_write",
			"legacy_prefs_open", "window_state_read", "window_state_write", "open_pricing_file", "opener":
			if initSeq == 0 {
				return fmt.Errorf("%s precedes business initialization", e.Event)
			}
		}
	}
	if inits != 1 || historyReads == 0 || sourceReads == 0 {
		return fmt.Errorf("expected one business initialization and real history/source reads; init=%d history=%d source=%d", inits, historyReads, sourceReads)
	}
	if preapproved {
		if writes != 0 || saved != 0 {
			return errors.New("already authorized restart unexpectedly saved consent")
		}
		return nil
	}
	if writes != 1 || saved != 1 || writeSeq == 0 || writeSeq >= savedSeq || savedSeq >= initSeq {
		return fmt.Errorf("expected one atomic write before receipt before initialization; writes=%d@%d saved=%d@%d init=%d", writes, writeSeq, saved, savedSeq, initSeq)
	}
	return nil
}

func verifyPrivacyRestartTrace(rows []privacyTraceEntry, priorEvents int) error {
	if priorEvents < 1 || priorEvents >= len(rows) {
		return errors.New("authorized restart left no new trace observations")
	}
	inits := 0
	for _, e := range rows[priorEvents:] {
		switch e.Event {
		case "settings_write":
			if e.Origin == "privacy_consent" || e.Origin == "legacy_ui_prefs_migration" {
				return fmt.Errorf("already authorized restart repeated a one-time settings write: %s", e.Origin)
			}
		case "consent_saved", "legacy_prefs_open":
			return fmt.Errorf("already authorized restart repeated a one-time event: %s", e.Event)
		case "business_init":
			inits++
		}
	}
	if inits != 1 {
		return fmt.Errorf("restart business initialization count = %d", inits)
	}
	return nil
}

type privacyPreferences struct {
	Theme, Zone, By, Colors, Rollups string
}

var (
	privacyHostPreferences     = privacyPreferences{"dark", "UTC", "project", "#D0214A", "detail_only"}
	privacyIsolatedPreferences = privacyPreferences{"light", "Asia/Tokyo", "model", "#187F9F", "auto"}
)

func privacyHostWebView(host string) string {
	return filepath.Join(host, "io.github.ywltby.tokenscope")
}
func privacyLegacyDB(dir string) string {
	return filepath.Join(dir, "EBWebView", "Default", "Local Storage", "leveldb")
}

func writePrivacyLevelDB(dir string, p privacyPreferences) error {
	// This is a genuine LevelDB with a CURRENT pointer, one checksummed
	// VersionEdit and one checksummed Chromium localStorage write batch.
	const comparator = "leveldb.BytewiseComparator"
	version := privacyLevelDBBlob([]byte{1}, comparator)
	version = append(version, 2, 3, 3, 4, 4, 0)
	const prefix = "_http://tauri.localhost\x00\x01"
	filters, err := json.Marshal(map[string]string{"by": p.By, "agent": "all", "rollupsMode": p.Rollups})
	if err != nil {
		return err
	}
	colors, err := json.Marshal(map[string]string{"input": p.Colors})
	if err != nil {
		return err
	}
	fields := [][2]string{{"tokenscope-theme", p.Theme}, {"tokenscope-tz", p.Zone},
		{"tokenscope-token-colors", string(colors)}, {"tokenscope-view-filters", string(filters)}}
	batch := binary.LittleEndian.AppendUint64(nil, 1)
	batch = binary.LittleEndian.AppendUint32(batch, uint32(len(fields)))
	for _, field := range fields {
		batch = privacyLevelDBBlob(append(batch, 1), prefix+field[0])
		batch = privacyLevelDBBlob(batch, "\x01"+field[1])
	}
	for name, raw := range map[string][]byte{
		"CURRENT":         []byte("MANIFEST-000002\n"),
		"MANIFEST-000002": privacyLevelDBRecord(version),
		"000003.log":      privacyLevelDBRecord(batch),
	} {
		if err := privacyWrite(filepath.Join(dir, name), raw); err != nil {
			return err
		}
	}
	return nil
}

func privacyLevelDBBlob(dst []byte, raw string) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(raw))), raw...)
}

func privacyLevelDBRecord(payload []byte) []byte {
	const full = 1
	table := crc32.MakeTable(crc32.Castagnoli)
	checksum := crc32.Update(crc32.Checksum([]byte{full}, table), table, payload)
	out := binary.LittleEndian.AppendUint32(nil, bits.RotateLeft32(checksum, -15)+0xa282ead8)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(payload)))
	return append(append(out, full), payload...)
}

func verifyPrivacyMigration(s settings.Settings, p *privacyPreferences) error {
	if p == nil {
		if s.Timezone != nil || s.UI != nil && (s.UI.Theme != nil || len(s.UI.TokenColors) != 0 || s.UI.ViewFilters != nil) {
			return errors.New("absent or rejected isolated preferences were replaced by foreign preferences")
		}
		return nil
	}
	if s.UI == nil || !s.UI.LegacyUIPrefsMigrated || s.UI.Theme == nil || *s.UI.Theme != p.Theme ||
		s.Timezone == nil || *s.Timezone != p.Zone || s.UI.TokenColors["input"] != p.Colors ||
		s.UI.ViewFilters == nil || s.UI.ViewFilters.By != p.By || s.UI.ViewFilters.RollupsMode != p.Rollups {
		return fmt.Errorf("migrated preferences do not match the isolated profile: stored=%+v UI=%+v", s, s.UI)
	}
	return nil
}

func seedPrivacyBusiness(c *Case, sidecars bool) error {
	dbPath := filepath.Join(c.Data, "history.db")
	if err := privacyRequireFreshSQLite(dbPath); err != nil {
		return err
	}
	db, err := history.Open(c.Ctx, dbPath)
	if err != nil {
		return err
	}
	if err := errors.Join(db.SetMeta(c.Ctx, "privacy_fixture", "preserve existing business data"), db.Close()); err != nil {
		return err
	}
	if sidecars {
		// Keep valid SQLite sidecars on disk without an open parent handle.
		// If the runtime touches them before consent, the hash/mtime
		// comparison witnesses it. The fixture is not restarted as a DB.
		writer, err := sqliteengine.OpenReadWriteChecked(dbPath, time.Second, func(conn *sqlite.Conn) error {
			_, err := conn.Config(sqlite.DBCONFIG_NO_CKPT_ON_CLOSE, true)
			return err
		})
		if err != nil {
			return err
		}
		_, err = writer.ExecContext(c.Ctx, `UPDATE history_meta SET value = ? WHERE key = 'privacy_fixture'`, "preseeded with live WAL")
		if err := errors.Join(err, writer.Close()); err != nil {
			return err
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if info, err := os.Stat(dbPath + suffix); err != nil || info.Size() == 0 {
				return fmt.Errorf("SQLite preseed did not leave a usable %s sidecar: %v", suffix, err)
			}
		}
	}
	for name, body := range map[string]string{
		"logs/privacy-preseeded.log": "preseeded application log\n",
		"view-cache.json":            "{\"fixture\":\"preseeded\"}\n",
		"pricing-modelsdev.json":     `{"v":2,"synced_at":"2026-11-27T08:00:00Z","entries":[{"id":"fixture/ac06-model","input":3,"output":15,"cache_read":0.3,"cache_write":3.75}]}` + "\n",
		"pricing-openrouter.json":    `{"v":2,"synced_at":"2026-11-27T08:00:00Z","entries":[{"id":"fixture/ac06-model","prompt":3,"completion":15,"cache_read":0.3,"cache_write":3.75}]}` + "\n",
	} {
		if err := privacyWrite(filepath.Join(c.Data, filepath.FromSlash(name)), []byte(body)); err != nil {
			return err
		}
	}
	return nil
}

type privacyNetwork struct {
	price, proxy         *httptest.Server
	priceHits, proxyHits atomic.Uint64
}

func newPrivacyNetwork() *privacyNetwork {
	n := &privacyNetwork{}
	n.price = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.priceHits.Add(1)
		http.Error(w, "unexpected pricing request during privacy check", http.StatusForbidden)
	}))
	n.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.proxyHits.Add(1)
		http.Error(w, "outbound disabled in privacy fixture", http.StatusForbidden)
	}))
	return n
}

func (n *privacyNetwork) close() { n.proxy.Close(); n.price.Close() }

func (n *privacyNetwork) env() map[string]string {
	return map[string]string{
		"TOKENSCOPE_ACCEPTANCE_PRICING_BASE": n.price.URL,
		"HTTP_PROXY":                         n.proxy.URL, "HTTPS_PROXY": n.proxy.URL,
		"NO_PROXY": "127.0.0.1,localhost",
	}
}

// A real file in a live supported source root guarantees that consent enables
// an actual source read, rather than only walking past disabled directories.
func seedPrivacyClaude(c *Case) error {
	line := `{"sessionId":"privacy-fixture","cwd":"/privacy/project","timestamp":"2026-11-28T12:00:00Z","type":"assistant","isSidechain":false,"message":{"id":"privacy-message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Synthetic"}],"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n"
	return privacyWrite(filepath.Join(c.Root, "sources", "claude", "projects", "privacy-project", "session.jsonl"), []byte(line))
}

func privacyCodeBuddyPath(c *Case) string {
	return filepath.Join(c.Root, "sources", "codebuddy-cli", "projects", "fixture-project", "privacy-session.jsonl")
}

func seedPrivacyCodeBuddy(c *Case) error {
	const line = `{"sessionId":"privacy-codebuddy","cwd":"/fixture/codebuddy","timestamp":1791900000000,"type":"message","role":"assistant","providerData":{"messageId":"m1","stepSeq":1,"model":"fixture-model","rawUsage":{"prompt_tokens":50,"prompt_cache_hit_tokens":30,"completion_tokens":5}}}`
	return privacyWrite(privacyCodeBuddyPath(c), []byte(line+"\n"))
}

func privacyCheckCodeBuddy(c *Case) (retErr error) {
	db, err := sqliteengine.OpenReadOnly(filepath.Join(c.Data, "history.db"), time.Second)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	var requests, input, output, read, write int64
	err = db.QueryRowContext(c.Ctx, `SELECT count(*), coalesce(sum(input_tokens),0), coalesce(sum(output_tokens),0),
		coalesce(sum(cache_read_tokens),0), coalesce(sum(cache_write_tokens),0)
		FROM usage_events WHERE app='codebuddy-cli' AND session_id='privacy-codebuddy'`).Scan(&requests, &input, &output, &read, &write)
	if err != nil {
		return err
	}
	if requests != 1 || input != 20 || output != 5 || read != 30 || write != 0 {
		return fmt.Errorf("CodeBuddy after consent: requests=%d input=%d output=%d read=%d write=%d", requests, input, output, read, write)
	}
	return nil
}

func privacyDelay(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func privacyDSHPath(c *Case) string {
	return filepath.Join(c.Root, "sources", "deepseek-harness", "sessions", "p", "s", "session.v4.jsonl")
}
func seedPrivacyDSH(c *Case) error {
	return privacyWrite(privacyDSHPath(c), []byte(`{"type":"session","id":"s","version":4,"isSeeded":false}
{"type":"request/header","seq":0,"data":{"header":{"config":{"reasoningEffort":"high"}}}}
{"type":"assistant/message","seq":1,"time":1796169600000,"data":{"turn":1,"step":1,"message":{"source":{"model":"fixture-dsh"}},"usage":{"inputTokens":17,"outputTokens":3,"cacheReadTokens":5}}}
`))
}
func checkPrivacyDSH(c *Case) error {
	rows, err := privacyReadProjection(c, "deepseek-harness")
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0].Session != "s" || rows[0].Record != `["slot",1,1,0]` || rows[0].Model != "fixture-dsh" || rows[0].Input != "17" || rows[0].Output != "3" || rows[0].Read != "5" || rows[0].Write != "0" {
		return fmt.Errorf("unexpected DeepSeek Harness usage: %+v", rows)
	}
	return nil
}

func privacyZCodePath(c *Case) string {
	return filepath.Join(c.Root, "sources", "zcode", "cli", "db", "db.sqlite")
}

func seedPrivacyZCode(c *Case) error {
	path := privacyZCodePath(c)
	if err := privacyRequireFreshSQLite(path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(c.Ctx, `CREATE TABLE model_usage (
    id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER,
    status TEXT, input_tokens INTEGER, output_tokens INTEGER,
    cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER);
INSERT INTO model_usage VALUES
    ('A','z-session','zcode-fixture-model',1796169600000,'completed',1000,100,300,200),
    ('B','z-session','zcode-fixture-model',1796169600000,'running',1000,100,300,200),
    ('C','z-session','zcode-fixture-model',1796169600001,'error',40,3,0,0);`)
	return errors.Join(err, db.Close())
}

func privacyCheckZCode(s *Session) error {
	if err := businessAppFilter(s, "ZCode"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 2, 12*time.Second); err != nil {
		return err
	}
	if err := businessGroupBy(s, "By model", "Usage by model"); err != nil {
		return err
	}
	if _, err := businessGroup(s, "zcode-fixture-model", 2); err != nil {
		return err
	}
	_, err := businessFindRow(s, "Request details", "ZCode request with total input and separate cache subsets", func(r businessTableRow) bool {
		// The persisted ordinary input is checked separately in privacyZCodeFacts.
		return slices.Contains(r.Text, "zcode-fixture-model") && len(r.Text) >= 8 &&
			slices.Equal(r.Text[4:8], []string{"1,000", "100", "200", "300"})
	})
	return err
}

func privacyZCodeFacts(c *Case) ([]privacyProjectionRow, error) {
	rows, err := privacyReadProjection(c, "zcode")
	if err != nil {
		return nil, err
	}
	if len(rows) != 2 {
		return nil, fmt.Errorf("expected two ZCode terminal requests, got %+v", rows)
	}
	for i, want := range [][5]string{{"A", "500", "100", "200", "300"}, {"C", "40", "3", "0", "0"}} {
		r := rows[i]
		if r.ID <= 0 || r.Key == "" || r.Session != "z-session" || r.Model != "zcode-fixture-model" ||
			[5]string{r.Record, r.Input, r.Output, r.Write, r.Read} != want {
			return nil, fmt.Errorf("unexpected ZCode request: %+v", r)
		}
	}
	return rows, nil
}

const privacyAntigravitySession = "agy-fixture-child"
const privacyProjectedModel = "claude-sonnet-4-5"

func seedPrivacyAntigravity(c *Case) (string, error) {
	profile := filepath.Join(c.Root, "sources", "antigravity-cli")
	if err := privacyWrite(filepath.Join(c.Data, "pricing.toml"), []byte(`[[model]]
prefix = "claude-sonnet-4-5"
input = 3.0
output = 15.0
cache_read = 0.3
cache_write = 3.75
`)); err != nil {
		return "", err
	}
	// Preserve the exact five facts and four net buckets of the old fixture.
	for session, raw := range map[string]string{
		"agy-fixture-main": `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","content":"<USER_REQUEST>Fixture request</USER_REQUEST><USER_SETTINGS_CHANGE>The user changed setting \u0060Model Selection\u0060 from None to Synthetic Agy Model (High). </USER_SETTINGS_CHANGE>"}
{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-10-07T06:00:01Z","input_tokens":40,"output_tokens":20,"cache_read_tokens":10}
{"step_index":3,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-10-07T06:00:03Z","input_tokens":9,"output_tokens":2,"cache_read_tokens":3}
{"step_index":4,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-10-07T06:00:04Z","model":"agy-fixture-explicit","input_tokens":31,"output_tokens":5,"cache_read_tokens":2}
`,
		privacyAntigravitySession: `{"step_index":0,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-10-07T06:01:00Z","input_tokens":13,"output_tokens":7,"cache_read_tokens":11}
`,
		"agy-fixture-unmapped": `{"step_index":0,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-10-07T06:02:00Z","model":"agy-fixture-explicit","input_tokens":17,"output_tokens":4,"cache_write_tokens":5}
`,
	} {
		transcript := filepath.Join(profile, "brain", session, ".system_generated", "logs", "transcript.jsonl")
		if err := privacyWrite(transcript, []byte(raw)); err != nil {
			return "", err
		}
	}
	dbPath := filepath.Join(profile, "conversations", privacyAntigravitySession+".db")
	if err := privacyRequireFreshSQLite(dbPath); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0700); err != nil {
		return "", err
	}
	db, err := sqliteengine.OpenReadWrite(dbPath, time.Second)
	if err != nil {
		return "", err
	}
	// The child's exact step selects generation 7. Prefer its tiered
	// concrete model over the fallback field and an unrelated row.
	response := privacyProtoField(19, []byte("synthetic-fallback-decoy"))
	response = append(response, privacyProtoField(21, []byte(privacyProjectedModel))...)
	generation := privacyProtoField(1, response)
	orphan := privacyProtoField(1, privacyProtoField(21, []byte("synthetic-orphan-decoy")))
	schema := fmt.Sprintf(`CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);
CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB);
INSERT INTO steps VALUES (0,15,X'a201021807');
INSERT INTO gen_metadata VALUES (0,X'%x'),(7,X'%x');`, orphan, generation)
	_, err = db.ExecContext(c.Ctx, schema)
	return dbPath, errors.Join(err, db.Close())
}

func privacyProtoField(id uint64, value []byte) []byte {
	p := binary.AppendUvarint(nil, id<<3|2)
	return append(binary.AppendUvarint(p, uint64(len(value))), value...)
}

func privacyCheckAntigravity(c *Case, s *Session) error {
	if err := s.Press("Antigravity CLI"); err != nil {
		return err
	}
	if err := s.Press("By model"); err != nil {
		return err
	}
	for _, label := range []string{"Usage by model", "Claude Sonnet 4.5 (latest)", "179"} {
		if _, err := s.Wait(label); err != nil {
			return fmt.Errorf("native projected model %q: %w", label, err)
		}
	}
	if has, err := s.Has("unknown"); err != nil || has {
		return fmt.Errorf("native dashboard has an unprojected Antigravity model: %t (%v)", has, err)
	}
	c.Record("antigravity_projected_model_ui", map[string]any{"model": privacyProjectedModel, "total_tokens": 179})
	return nil
}

type privacyProjectionRow struct {
	ID                          int64
	Key, Session, Record, Model string
	Input, Output, Write, Read  string
}

func privacyReadProjection(c *Case, app string) (out []privacyProjectionRow, retErr error) {
	db, err := sqliteengine.OpenReadOnly(filepath.Join(c.Data, "history.db"), time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	rows, err := db.QueryContext(c.Ctx, `SELECT id,event_key,session_id,record_id,model_raw,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens
	FROM usage_events WHERE app=? ORDER BY session_id,record_id`, app)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row privacyProjectionRow
		if err := rows.Scan(&row.ID, &row.Key, &row.Session, &row.Record, &row.Model, &row.Input, &row.Output, &row.Write, &row.Read); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func privacyProjectionFacts(c *Case) ([]privacyProjectionRow, error) {
	out, err := privacyReadProjection(c, "antigravity-cli")
	if err != nil {
		return nil, err
	}
	want := []struct {
		session, record string
		tokens          [4]string
	}{
		{privacyAntigravitySession, "0", [4]string{"13", "7", "0", "11"}},
		{"agy-fixture-main", "1", [4]string{"40", "20", "0", "10"}},
		{"agy-fixture-main", "3", [4]string{"9", "2", "0", "3"}},
		{"agy-fixture-main", "4", [4]string{"31", "5", "0", "2"}},
		{"agy-fixture-unmapped", "0", [4]string{"17", "4", "5", "0"}},
	}
	if len(want) != len(out) {
		return nil, fmt.Errorf("expected five unique projected Antigravity requests, got %+v", out)
	}
	keys := map[string]bool{}
	for i, want := range want {
		row := out[i]
		if row.ID <= 0 || row.Key == "" || keys[row.Key] || row.Session != want.session || row.Record != want.record ||
			i == 0 && row.Model != privacyProjectedModel || [4]string{row.Input, row.Output, row.Write, row.Read} != want.tokens {
			return nil, fmt.Errorf("incorrect native projection for %s step %s: %+v", want.session, want.record, row)
		}
		keys[row.Key] = true
	}
	return out, nil
}
