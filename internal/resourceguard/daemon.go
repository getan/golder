package resourceguard

// GuardianHelperFlag selects the internal per-user supervisor process. It must
// be handled before normal CLI or GUI initialization and must not accept a
// model-specified state path or command to execute.
const GuardianHelperFlag = "--resource-guardian"
