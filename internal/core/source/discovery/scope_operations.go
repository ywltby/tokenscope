package discovery

import "os"

// CanonicalPath resolves the physical spelling used for source ownership.
func CanonicalPath(path string) (string, error) {
	return canonicalLedgerPath(path)
}

// ScopedPath canonicalizes a candidate without following any target outside
// the verified acceptance root. It never opens a real out-of-scope candidate.
func ScopedPath(path, acceptanceRoot string) (string, error) {
	scope, err := newAcceptanceScope(acceptanceRoot)
	if err != nil {
		return "", err
	}
	return scope.resolve(path)
}

// ReadScopedDirectory enumerates through the anchored acceptance root.
func ReadScopedDirectory(path, acceptanceRoot string) ([]os.DirEntry, error) {
	scope, err := newAcceptanceScope(acceptanceRoot)
	if err != nil {
		return nil, err
	}
	return scope.readDir(path)
}
