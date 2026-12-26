package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
)

// TranscriptEvidence contains only the projection needed for a session event.
// The transient request/message IDs never leave the reader.
type TranscriptEvidence struct {
	Requests int64
	Model    string
}

type assistantRecord struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	Sidechain bool   `json:"isSidechain"`
	APIError  bool   `json:"isApiErrorMessage"`
	RequestID string `json:"requestId"`
	Anchor    struct {
		RequestID string `json:"requestId"`
	} `json:"requestTokenAnchor"`
	Message struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage struct {
			RequestID string `json:"request_id"`
		} `json:"usage"`
	} `json:"message"`
}

// ReadTranscript counts distinct main-chain responses, including versions
// whose final usage block is absent or contains only zero placeholders.
func ReadTranscript(ctx context.Context, r io.Reader, sessionID, latest string) (TranscriptEvidence, error) {
	var evidence TranscriptEvidence
	// Different streaming blocks can expose different subsets of the IDs.
	// Join the two namespaces instead of counting both forms of the same reply.
	requests := make(map[string]bool)
	messages := make(map[string]string)
	var atLatest TranscriptEvidence
	err := source.ForEachLine(r, func(line string, _ uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row assistantRecord
		if json.Unmarshal([]byte(line), &row) != nil || row.Type != "assistant" || row.SessionID != sessionID || row.APIError || row.Sidechain || row.Message.Model == "<synthetic>" {
			return nil
		}
		rid := strings.TrimSpace(row.Anchor.RequestID)
		if rid == "" {
			rid = strings.TrimSpace(row.Message.Usage.RequestID)
		}
		if rid == "" {
			rid = strings.TrimSpace(row.RequestID)
		}
		mid := strings.TrimSpace(row.Message.ID)
		if rid == "" && mid == "" {
			return nil
		}
		linked, seen := messages[mid]
		if rid == "" {
			rid = linked
		}
		if rid != "" {
			if !requests[rid] {
				requests[rid] = true
				evidence.Requests++
			}
			if mid != "" {
				if seen && linked == "" {
					evidence.Requests--
				}
				messages[mid] = rid
			}
		} else if !seen {
			evidence.Requests++
			messages[mid] = ""
		}
		label := modelLabel(row.Message.Model)
		if label != "" {
			if evidence.Model == "" {
				evidence.Model = label
			} else if evidence.Model != label {
				evidence.Model = model.MixedModels
			}
		}
		if latest != "" && (rid == latest || mid == latest) {
			atLatest = evidence
		}
		return nil
	})
	if err != nil {
		return TranscriptEvidence{}, err
	}
	// A transcript may already contain the next turn while state is being saved.
	if atLatest.Requests > 0 {
		return atLatest, nil
	}
	return evidence, nil
}

func (in *sessionInput) evidence(ctx context.Context, s Session) (TranscriptEvidence, error) {
	f, err := in.openTranscript()
	if errors.Is(err, fs.ErrNotExist) {
		return TranscriptEvidence{}, nil
	}
	if err != nil {
		return TranscriptEvidence{}, err
	}
	// Directory discovery can have consumed a buffered prefix of this descriptor.
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return TranscriptEvidence{}, err
	}
	return ReadTranscript(ctx, f, s.SessionID, s.Usage.LatestRequestID)
}
