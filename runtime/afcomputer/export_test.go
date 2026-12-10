package afcomputer

// SetWalkLimit lowers the files grep and glob walk, for a test.
func SetWalkLimit(n int) (restore func()) {
	old := walkLimit
	walkLimit = n
	return func() { walkLimit = old }
}

// KillProcessGroup is killProcessGroup, for a test.
var KillProcessGroup = killProcessGroup

// EnvAllowlist is envAllowlist, for a test.
var EnvAllowlist = envAllowlist

// SetAfterDirIDStat sets the hook DirID runs between its check and its
// resolution, for a test.
func SetAfterDirIDStat(f func()) (restore func()) {
	old := afterDirIDStat
	afterDirIDStat = f
	return func() { afterDirIDStat = old }
}
