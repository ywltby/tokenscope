package antigravityide

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"google.golang.org/protobuf/encoding/protowire"
)

// 1.16.5 stores each conversation as a 12-byte AES-GCM nonce followed by the
// ciphertext and tag of the serialized gemini_coder.Trajectory. Only the
// projection needed by Read is decoded; message text, prompts, media and
// unknown fields are skipped without being retained. Format details:
// docs/research/2026-12-24-antigravity-ide-direct-read.md.

const (
	// MaxFileBytes bounds one conversation before and after decryption.
	MaxFileBytes      = 256 << 20
	maxTotalResponses = 500000
	stepStatusDone    = 3
)

// ParseRevision participates in the source-file cache context. Change it only
// when a projection or validation rule changes the set of emitted usage facts.
const ParseRevision = "ide-pb-v2"

// DirectPages decrypts one 1.16.5 conversational .pb in memory and returns
// the bounded projection consumed by Read.
func DirectPages(ctx context.Context, cascade string, raw []byte) (Pages, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validID(cascade) {
		return nil, errIncomplete
	}
	if len(raw) > MaxFileBytes {
		return nil, errLimit
	}
	reader, err := readerFrom(ctx)
	if err != nil {
		return nil, err
	}
	key, err := reader.key()
	if err != nil {
		return nil, err
	}
	plain, err := decryptConversation(raw, key)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	d := directDecoder{ctx: ctx}
	p, err := d.trajectory(plain)
	if err != nil {
		return nil, err
	}
	if p.header.CascadeID != cascade {
		return nil, errIncomplete
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return p, nil
}

func decryptConversation(raw, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errIncomplete
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errIncomplete
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errIncomplete
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return nil, errIncomplete
	}
	return plain, nil
}

type directPages struct {
	header     Header
	steps      []Step
	generators []Generator
}

func (p *directPages) Head(ctx context.Context) (Header, error) {
	if err := ctx.Err(); err != nil {
		return Header{}, err
	}
	return p.header, nil
}

func (p *directPages) StepPage(ctx context.Context, offset int) ([]Step, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || offset > len(p.steps) {
		return nil, errIncomplete
	}
	return p.steps[offset:], nil
}

func (p *directPages) GeneratorPage(ctx context.Context, offset int) ([]Generator, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || offset > len(p.generators) {
		return nil, errIncomplete
	}
	return p.generators[offset:], nil
}

type directField struct {
	num protowire.Number
	typ protowire.Type
	v   uint64
	b   []byte
}

type directDecoder struct {
	ctx      context.Context
	attempts int
	fields   int
}

func (d *directDecoder) tick() error {
	d.fields++
	if d.fields&1023 == 0 {
		return d.ctx.Err()
	}
	return nil
}

func (d *directDecoder) walk(b []byte, visit func(directField) error) error {
	for len(b) > 0 {
		if err := d.tick(); err != nil {
			return err
		}
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || !num.IsValid() {
			return errIncomplete
		}
		b = b[n:]
		f := directField{num: num, typ: typ}
		switch typ {
		case protowire.VarintType:
			f.v, n = protowire.ConsumeVarint(b)
		case protowire.Fixed32Type:
			_, n = protowire.ConsumeFixed32(b)
		case protowire.Fixed64Type:
			_, n = protowire.ConsumeFixed64(b)
		case protowire.BytesType:
			f.b, n = protowire.ConsumeBytes(b)
		default:
			return errIncomplete
		}
		if n < 0 {
			return errIncomplete
		}
		if err := visit(f); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func directBytes(f directField) ([]byte, error) {
	if f.typ != protowire.BytesType {
		return nil, errIncomplete
	}
	return f.b, nil
}

func directString(f directField) (string, error) {
	b, err := directBytes(f)
	if err != nil || !utf8.Valid(b) {
		return "", errIncomplete
	}
	return string(b), nil
}

func directUint32(f directField) (int, error) {
	if f.typ != protowire.VarintType || f.v > 0xffffffff {
		return 0, errIncomplete
	}
	return int(f.v), nil
}

type directTimestamp struct {
	present        bool
	seconds, nanos int64
}

const (
	minTimestampSeconds = -62135596800
	maxTimestampSeconds = 253402300799
)

func (d *directDecoder) timestamp(ts *directTimestamp, b []byte) error {
	ts.present = true
	return d.walk(b, func(f directField) error {
		switch f.num {
		case 1:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			ts.seconds = int64(f.v)
		case 2:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			ts.nanos = int64(f.v)
		}
		return nil
	})
}

func timestampText(ts directTimestamp) (string, error) {
	if !ts.present {
		return "", nil
	}
	if ts.seconds < minTimestampSeconds || ts.seconds > maxTimestampSeconds || ts.nanos < 0 || ts.nanos >= 1_000_000_000 {
		return "", errIncomplete
	}
	return time.Unix(ts.seconds, ts.nanos).UTC().Format(time.RFC3339Nano), nil
}

func directModel(id, provider uint64) string {
	// The 1.16.5 placeholder IDs are only verified with these API providers.
	const googleGemini, anthropicVertex = 24, 26
	switch {
	case id == 312:
		return "gemini-2.5-flash"
	case id == 330:
		return "gemini-2.5-flash-lite"
	case id == 1008 && provider == googleGemini:
		return "gemini-3-pro-high"
	case id == 1012 && provider == anthropicVertex:
		return "claude-opus-4-5-thinking"
	case id == 1018 && provider == googleGemini:
		return "gemini-3-flash"
	case id == 1026 && provider == anthropicVertex:
		return "claude-opus-4-6-thinking"
	default:
		return ""
	}
}

func (d *directDecoder) usage(u *Usage, b []byte) error {
	err := d.walk(b, func(f directField) error {
		switch f.num {
		case 1, 6:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			field := &u.modelID
			if f.num == 6 {
				field = &u.apiProvider
			}
			if *field != 0 && *field != f.v {
				return errConflict
			}
			*field = f.v
		case 2:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			u.InputTokens = Counter(f.v)
		case 3:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			u.OutputTokens = Counter(f.v)
		case 4:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			u.CacheWriteTokens = Counter(f.v)
		case 5:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			u.CacheReadTokens = Counter(f.v)
		case 9:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			u.ThinkingOutputTokens = Counter(f.v)
			u.thinking = f.v != 0
		case 10:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			u.ResponseOutputTokens = Counter(f.v)
			u.response = f.v != 0
		case 11:
			s, err := directString(f)
			if err != nil {
				return err
			}
			u.ResponseID = s
		}
		return nil
	})
	u.Model = directModel(u.modelID, u.apiProvider)
	return err
}

func (d *directDecoder) retry(b []byte) (Attempt, error) {
	if d.attempts >= maxAttempts {
		return Attempt{}, errLimit
	}
	d.attempts++
	var a Attempt
	err := d.walk(b, func(f directField) error {
		switch f.num {
		case 2:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if a.Usage == nil {
				a.Usage = &Usage{}
			}
			return d.usage(a.Usage, data)
		case 3:
			data, err := directBytes(f)
			if err != nil || !utf8.Valid(data) {
				return errIncomplete
			}
			a.Failed = len(data) != 0
		}
		return nil
	})
	return a, err
}

func (d *directDecoder) source(s *Source, b []byte) error {
	return d.walk(b, func(f directField) error {
		switch f.num {
		case 1:
			trajectory, err := directString(f)
			if err != nil {
				return err
			}
			s.TrajectoryID = trajectory
		case 2:
			step, err := directUint32(f)
			if err != nil {
				return err
			}
			s.Step = step
		case 3:
			generator, err := directUint32(f)
			if err != nil {
				return err
			}
			s.Generator = generator
		case 4:
			cascade, err := directString(f)
			if err != nil {
				return err
			}
			s.CascadeID = cascade
		}
		return nil
	})
}

type directStepMeta struct {
	created directTimestamp
	usage   *Usage
	retries []Attempt
	source  *Source
}

func (d *directDecoder) stepMeta(m *directStepMeta, b []byte) error {
	return d.walk(b, func(f directField) error {
		switch f.num {
		case 1:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			return d.timestamp(&m.created, data)
		case 9:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if m.usage == nil {
				m.usage = &Usage{}
			}
			return d.usage(m.usage, data)
		case 20:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if m.source == nil {
				m.source = &Source{}
			}
			return d.source(m.source, data)
		case 28:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			a, err := d.retry(data)
			if err != nil {
				return err
			}
			m.retries = append(m.retries, a)
		}
		return nil
	})
}

func directStepKind(v uint64) string {
	switch v {
	case 5:
		return "CODE_ACTION"
	case 14:
		return "USER_INPUT"
	case 15:
		return "PLANNER_RESPONSE"
	case 17:
		return "ERROR_MESSAGE"
	case 23:
		return "CHECKPOINT"
	case 83:
		return "CODE_ACKNOWLEDGEMENT"
	case 85:
		return "BROWSER_SUBAGENT"
	case 90:
		return "EPHEMERAL_MESSAGE"
	case 98:
		return "CONVERSATION_HISTORY"
	case 99:
		return "KNOWLEDGE_ARTIFACTS"
	default:
		return "TYPE_" + strconv.FormatUint(v, 10)
	}
}

func (d *directDecoder) step(b []byte) (Step, error) {
	var kind, status uint64
	var meta directStepMeta
	err := d.walk(b, func(f directField) error {
		switch f.num {
		case 1:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			kind = f.v
		case 4:
			if f.typ != protowire.VarintType {
				return errIncomplete
			}
			status = f.v
		case 5:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			return d.stepMeta(&meta, data)
		}
		return nil
	})
	if err != nil {
		return Step{}, err
	}
	s := Step{Kind: directStepKind(kind), Source: meta.source}
	if s.Kind == "CHECKPOINT" || s.Kind == "BROWSER_SUBAGENT" {
		created, err := timestampText(meta.created)
		if err != nil {
			return Step{}, err
		}
		s.GroupUsage = GroupUsage{CreatedAt: created, Usage: meta.usage, RetryInfos: meta.retries, Failed: status != stepStatusDone}
	}
	return s, nil
}

type directChat struct {
	created directTimestamp
	usage   *Usage
	retries []Attempt
}

func (d *directDecoder) chatModel(c *directChat, b []byte) error {
	return d.walk(b, func(f directField) error {
		switch f.num {
		case 4:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if c.usage == nil {
				c.usage = &Usage{}
			}
			return d.usage(c.usage, data)
		case 9:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			return d.walk(data, func(start directField) error {
				if start.num != 4 {
					return nil
				}
				ts, err := directBytes(start)
				if err != nil {
					return err
				}
				return d.timestamp(&c.created, ts)
			})
		case 17:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			a, err := d.retry(data)
			if err != nil {
				return err
			}
			c.retries = append(c.retries, a)
		}
		return nil
	})
}

func (d *directDecoder) generator(b []byte) (Generator, error) {
	var chat *directChat
	var indices []int
	var failed bool
	err := d.walk(b, func(f directField) error {
		switch f.num {
		case 1:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if chat == nil {
				chat = &directChat{}
			}
			return d.chatModel(chat, data)
		case 2:
			switch f.typ {
			case protowire.VarintType:
				v, err := directUint32(f)
				if err != nil || len(indices) >= maxRows {
					if err != nil {
						return err
					}
					return errLimit
				}
				indices = append(indices, v)
			case protowire.BytesType:
				packed := f.b
				for len(packed) > 0 {
					value, n := protowire.ConsumeVarint(packed)
					if n < 0 || value > 0xffffffff {
						return errIncomplete
					}
					if len(indices) >= maxRows {
						return errLimit
					}
					indices = append(indices, int(value))
					packed = packed[n:]
				}
			default:
				return errIncomplete
			}
		case 5:
			data, err := directBytes(f)
			if err != nil || !utf8.Valid(data) {
				return errIncomplete
			}
			failed = len(data) != 0
		}
		return nil
	})
	if err != nil {
		return Generator{}, err
	}
	g := Generator{StepIndices: indices}
	g.Failed = failed
	if chat != nil {
		created, err := timestampText(chat.created)
		if err != nil {
			return Generator{}, err
		}
		g.CreatedAt = created
		g.Usage = chat.usage
		g.RetryInfos = chat.retries
	}
	return g, nil
}

type directTrajectoryMetadata struct {
	workspaces int
	uri        string
}

func (d *directDecoder) workspace(uri *string, b []byte) error {
	return d.walk(b, func(f directField) error {
		if f.num != 1 {
			return nil
		}
		s, err := directString(f)
		if err != nil {
			return err
		}
		*uri = s
		return nil
	})
}

func (d *directDecoder) trajectoryMetadata(m *directTrajectoryMetadata, b []byte) error {
	return d.walk(b, func(f directField) error {
		if f.num != 1 {
			return nil
		}
		data, err := directBytes(f)
		if err != nil {
			return err
		}
		var uri string
		if err := d.workspace(&uri, data); err != nil {
			return err
		}
		m.workspaces++
		if m.workspaces == 1 {
			m.uri = uri
		} else {
			m.uri = ""
		}
		return nil
	})
}

func (d *directDecoder) trajectory(b []byte) (*directPages, error) {
	var header Header
	reader, err := readerFrom(d.ctx)
	if err != nil {
		return nil, err
	}
	header.Version = reader.version
	var steps []Step
	var generators []Generator
	var metadata directTrajectoryMetadata
	err = d.walk(b, func(f directField) error {
		switch f.num {
		case 1:
			trajectory, err := directString(f)
			if err != nil {
				return err
			}
			header.TrajectoryID = trajectory
		case 2:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if len(steps) >= maxRows {
				return errLimit
			}
			step, err := d.step(data)
			if err != nil {
				return err
			}
			step.Index = len(steps)
			steps = append(steps, step)
		case 3:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if len(generators) >= maxRows {
				return errLimit
			}
			generator, err := d.generator(data)
			if err != nil {
				return err
			}
			generator.Index = len(generators)
			generators = append(generators, generator)
		case 6:
			cascade, err := directString(f)
			if err != nil {
				return err
			}
			header.CascadeID = cascade
		case 7:
			data, err := directBytes(f)
			if err != nil {
				return err
			}
			if err := d.trajectoryMetadata(&metadata, data); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	header.Steps = len(steps)
	header.Generators = len(generators)
	if metadata.workspaces == 1 {
		header.Project, _ = projectpath.Normalize(metadata.uri)
	}
	return &directPages{header: header, steps: steps, generators: generators}, nil
}

// DirectInventory is an aggregate over fully decoded conversations. It holds
// no identifiers, timestamps, paths, message text or other source content.
type DirectInventory struct {
	Files, Empty, Skipped, Sessions                                 int
	Steps, Generators, Groups, Responses, Main, Checkpoint, Browser int
	FailedAttempts                                                  int
	Tokens, Input, Output, CacheRead, CacheWrite                    string
}

// InspectDirect is the opt-in research check for the pure-file reader. It
// decrypts and projects compatible files below one explicit conversations
// directory and never starts or connects to an IDE or other application.
func InspectDirect(ctx context.Context, dir string) (DirectInventory, error) {
	var inv DirectInventory
	if filepath.Base(dir) != "conversations" || ordinaryDir(dir) != nil {
		return inv, errUnsafe
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	ctx, err := PrepareReader(ctx, LocalInstallation)
	if err != nil {
		return inv, err
	}
	open, err := os.Open(dir)
	if err != nil {
		return inv, errUnsafe
	}
	defer open.Close()
	entries, err := open.ReadDir(10001)
	if err != nil && !errors.Is(err, io.EOF) {
		return inv, errUnsafe
	}
	if len(entries) > 10000 {
		return inv, errLimit
	}
	var all []Response
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return DirectInventory{}, err
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".pb") {
			continue
		}
		id := sessionName(e.Name())
		if id == "" || !e.Type().IsRegular() {
			inv.Skipped++
			continue
		}
		err = WithStableFile(ctx, filepath.Join(dir, e.Name()), MaxFileBytes, func(b []byte) error {
			inv.Files++
			if len(b) == 0 {
				inv.Empty++
				return nil
			}
			pages, err := DirectPages(ctx, id, b)
			if err != nil {
				return err
			}
			rows, err := Read(ctx, id, pages)
			if err != nil {
				return err
			}
			head, err := pages.Head(ctx)
			if err != nil {
				return err
			}
			if len(all)+len(rows) > maxTotalResponses {
				return errLimit
			}
			all = append(all, rows...)
			inv.Sessions++
			inv.Steps += head.Steps
			inv.Generators += head.Generators
			return nil
		})
		if err != nil {
			return DirectInventory{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return DirectInventory{}, err
	}
	unique, err := Merge(nil, all)
	if err != nil {
		return DirectInventory{}, err
	}
	groups := map[GroupKey]bool{}
	var counts model.BigTokenCounts
	for _, r := range unique {
		groups[r.Group] = true
		switch r.Group.Kind {
		case "MAIN":
			inv.Main++
		case "CHECKPOINT":
			inv.Checkpoint++
		case "BROWSER_SUBAGENT":
			inv.Browser++
		}
		if r.AttemptFailed {
			inv.FailedAttempts++
		}
		counts = counts.AddCounts(r.Counts)
	}
	inv.Groups, inv.Responses = len(groups), len(unique)
	inv.Tokens = counts.Total().String()
	inv.Input, inv.Output = counts.Input.String(), counts.Output.String()
	inv.CacheRead, inv.CacheWrite = counts.CacheRead.String(), counts.CacheWrite.String()
	return inv, nil
}
