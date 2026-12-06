package history

// These aliases expose the independently frozen Rust DDL to external-package
// integration tests without exporting any migration API in production.
const (
	PortTestHistoryV1 = rustV1Fixture + "PRAGMA user_version=1;"
	PortTestHistoryV2 = rustV1Fixture + rustV2Fixture + "PRAGMA user_version=2;"
)
