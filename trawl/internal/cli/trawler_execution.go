package cli

import (
	"fmt"

	"github.com/opentrawl/opentrawl/trawlkit"
)

func (r *Runtime) trawlerExecutor() trawlkit.TrawlerExecutor {
	return trawlkit.NewTrawlerExecutor(trawlkit.TrawlerExecutorOptions{
		StateRoot: r.stateRoot,
		Timeout:   r.timeout,
		Verbosity: r.verbosity(),
		Stderr:    r.output.DiagnosticLogStream(),
	})
}

func trawlerDiscoveryFailure(trawler InstalledTrawler) error {
	if trawler.TrawlerDiscoveryError != nil {
		return trawler.TrawlerDiscoveryError
	}
	return fmt.Errorf("%s is not registered", installedTrawlerIdentityText(trawler))
}
