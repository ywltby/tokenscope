package settings

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/BurntSushi/toml"
)

// ConsentCheck is a comparable snapshot of just the four root keys. A missing
// key differs from an explicit false, including while a wizard is open.
type ConsentCheck struct {
	State                   ConsentState
	present                 uint8
	policy, agreement       bool
	policyRev, agreementRev uint8
}

var ErrConsentChanged = errors.New("协议确认状态已变化，请重新检查")

func decodeConsent(doc fieldTable, s *Settings) (ConsentCheck, error) {
	var check ConsentCheck
	for i, entry := range []field{
		{"privacy_policy_accepted", &s.PrivacyPolicyAccepted},
		{"privacy_policy_revision", &s.PrivacyPolicyRevision},
		{"user_agreement_accepted", &s.UserAgreementAccepted},
		{"user_agreement_revision", &s.UserAgreementRevision},
	} {
		found, err := doc.read(entry.key, entry.dst)
		if err != nil {
			return ConsentCheck{State: ConsentUnreadable}, err
		}
		if found {
			check.present |= 1 << i
		}
	}
	check.State = s.consentState()
	check.policy, check.agreement = s.PrivacyPolicyAccepted, s.UserAgreementAccepted
	if s.PrivacyPolicyRevision != nil {
		check.policyRev = *s.PrivacyPolicyRevision
	}
	if s.UserAgreementRevision != nil {
		check.agreementRev = *s.UserAgreementRevision
	}
	return check, nil
}

// PeekConsent validates TOML syntax but does not load other preferences,
// migrate settings.json, create files, or authorize a business runtime.
func PeekConsent(path string) (ConsentCheck, error) {
	data, err := readSettingsBytes(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ConsentCheck{State: ConsentMissing}, nil
	}
	if err != nil {
		return ConsentCheck{State: ConsentUnreadable}, err
	}
	doc, err := readTOML(data)
	if err != nil {
		return ConsentCheck{State: ConsentUnreadable}, err
	}
	return decodeConsent(doc, &Settings{})
}

// LoadConsented checks the same complete snapshot that will initialize the app.
// Never fall back to legacy JSON or defaults if the file has disappeared.
func LoadConsented(path string) (Settings, error) {
	release, err := lockSettings(path)
	if err != nil {
		return Settings{}, err
	}
	defer release()
	s, err := loadTOML(path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && s.consentState() != ConsentGranted) {
		return Settings{}, ErrConsentChanged
	}
	return s, err
}

// CommitConsent is called only after explicit approval and successful install.
// Bind approval to the reviewed fields, merging other edits from the latest file.
func CommitConsent(path string, reviewed ConsentCheck) error {
	return saveConsent(path, &reviewed)
}

func AcceptPrivacyPolicy(path string) error { return saveConsent(path, nil) }

func saveConsent(path string, reviewed *ConsentCheck) error {
	release, err := lockSettings(path)
	if err != nil {
		return err
	}
	defer release()
	data, err := readSettingsBytes(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if reviewed != nil && reviewed.State != ConsentMissing {
			return ErrConsentChanged
		}
		// A legacy JSON file can supply preferences only after the user agrees.
		s, err := Load(path)
		if err != nil {
			return err
		}
		policy, agreement := PrivacyPolicyRevision, PrivacyPolicyRevision
		s.PrivacyPolicyAccepted, s.UserAgreementAccepted = true, true
		s.PrivacyPolicyRevision, s.UserAgreementRevision = &policy, &agreement
		if err := saveLocked(path, "privacy_consent", s); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		doc, err := readTOML(data)
		if err != nil {
			return err
		}
		if _, err = decodeSettings(doc); err != nil {
			return err
		}
		current, err := decodeConsent(doc, &Settings{})
		if err != nil {
			return err
		}
		if reviewed != nil && current != *reviewed {
			return ErrConsentChanged
		}
		if current.State == ConsentGranted {
			return nil
		}
		// A typed settings round trip drops unrecognized keys and normalizes
		// legacy sources. An install must not rewrite those preferences.
		root := make(map[string]any)
		if err = toml.Unmarshal(data, &root); err != nil {
			return err
		}
		root["privacy_policy_accepted"], root["user_agreement_accepted"] = true, true
		root["privacy_policy_revision"], root["user_agreement_revision"] = PrivacyPolicyRevision, PrivacyPolicyRevision
		body, err := toml.Marshal(root)
		if err != nil {
			return fmt.Errorf("编码设置失败: %w", err)
		}
		if err = writeSettingsFile(path, "privacy_consent", append([]byte(settingsHeader), body...)); err != nil {
			return err
		}
	}
	state, err := ReadConsent(path)
	if err != nil {
		return err
	}
	if state != ConsentGranted {
		return ErrConsentChanged
	}
	return nil
}

func readSettingsBytes(path string) ([]byte, error) {
	tomlFileMu.RLock()
	defer tomlFileMu.RUnlock()
	return os.ReadFile(path)
}

func lockSettings(path string) (func(), error) {
	writeMu.Lock()
	release, err := lockProcessSettings(path)
	if err != nil {
		writeMu.Unlock()
		return nil, err
	}
	return func() { release(); writeMu.Unlock() }, nil
}
