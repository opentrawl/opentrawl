package trawlkit

import (
	"errors"
	"path/filepath"
)

type resolvedTrawlerArchivePaths struct {
	StateRoot         string
	RegisteredTrawler *RegisteredTrawlerIdentity
	Base              string
	TrawlerArchivePaths
}

func resolveTrawlerArchivePaths(stateRoot string, registeredTrawler *RegisteredTrawlerIdentity) (resolvedTrawlerArchivePaths, error) {
	registeredTrawlerIdentityText := RegisteredTrawlerIdentityText(registeredTrawler)
	if registeredTrawlerIdentityText == "" {
		return resolvedTrawlerArchivePaths{}, errors.New("registered trawler identity is required")
	}
	root, err := ResolveStateRoot(stateRoot)
	if err != nil {
		return resolvedTrawlerArchivePaths{}, err
	}
	base := filepath.Join(root, registeredTrawlerIdentityText)
	return resolvedTrawlerArchivePaths{
		StateRoot:         root,
		RegisteredTrawler: registeredTrawler,
		Base:              base,
		TrawlerArchivePaths: TrawlerArchivePaths{
			TrawlerArchiveDirectoryPath: base,
			TrawlerArchivePath:          filepath.Join(base, registeredTrawlerIdentityText+".db"),
			TrawlerConfigurationPath:    TrawlerConfigurationFilePath(filepath.Join(base, "config.toml")),
		},
	}, nil
}
