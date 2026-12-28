package render

// PluginSourceURL points to a source directory at a specific commit.
type PluginSourceURL string

func (output TrawlCommandOutput) WritePluginSourceURLs(sources []PluginSourceURL) error {
	if len(sources) == 0 {
		return writeLine(output.standardOutput, "No plugins/trawl-ID directories found at this revision.")
	}
	for _, source := range sources {
		if err := writeLine(output.standardOutput, string(source)); err != nil {
			return err
		}
	}
	return nil
}
