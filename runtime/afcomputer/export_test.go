package afcomputer

// SetWalkLimit lowers the files grep and glob walk, for a test.
func SetWalkLimit(n int) (restore func()) {
	old := walkLimit
	walkLimit = n
	return func() { walkLimit = old }
}

// KillProcessGroup is killProcessGroup, for a test.
var KillProcessGroup = killProcessGroup
