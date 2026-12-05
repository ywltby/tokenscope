package settings

import "fmt"

// DefaultCollectIntervalSecs is the effective interval for absent settings.
const DefaultCollectIntervalSecs = 300

// ValidateCollectIntervalSecs checks an explicitly chosen value for saving.
// Loading existing settings must still preserve any manually edited value.
func ValidateCollectIntervalSecs(value uint32) error {
	switch value {
	case 5, 10, 30, 60, 300, 600:
		return nil
	default:
		return fmt.Errorf("自动读取间隔 %d 秒不受支持：只接受 5 / 10 / 30 / 60 / 300 / 600 秒（界面显示为 5s、10s、30s、1m、5m、10m）", value)
	}
}

// ResolveCollectIntervalSecs returns the effective elapsed interval and
// whether the caller should warn about an invalid stored value.
func ResolveCollectIntervalSecs(value *uint32) (seconds uint32, warn bool) {
	if value == nil {
		return DefaultCollectIntervalSecs, false
	}
	if ValidateCollectIntervalSecs(*value) != nil {
		return DefaultCollectIntervalSecs, true
	}
	return *value, false
}
