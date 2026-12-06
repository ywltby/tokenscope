//go:build !acceptance

package acceptance

func BootstrapTrace(_ Config) error                   { return nil }
func Record(_ string, _ map[string]any) error         { return nil }
func RecordPath(_, _ string, _ map[string]any) error  { return nil }
func ConsentSaved(_ string) error                     { return nil }
func RecordOpener(_ string) (bool, error)             { return false, nil }
func PricingURL(defaultURL, _ string) (string, error) { return defaultURL, nil }
