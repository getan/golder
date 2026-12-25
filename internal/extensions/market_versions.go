package extensions

// Compatibility pins used by the pre-market helper update entry points. New
// installs read the signed market catalog; these values keep older GUI/TUI
// flows able to fetch the same independent helper releases during migration.
const (
	LarkMarketVersion = "1.5.73"
	DocxMarketVersion = "1.1.0"
)
