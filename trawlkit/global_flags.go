package trawlkit

type globalOptions struct {
	verbosity int
	stateRoot string
	runID     string
}

// runnerOwnedGlobalFlagNames are the options no trawler's command may declare.
func runnerOwnedGlobalFlagNames() map[string]struct{} {
	return map[string]struct{}{"v": {}, "verbose": {}, "vv": {}, "version": {}, "h": {}, "help": {}}
}
