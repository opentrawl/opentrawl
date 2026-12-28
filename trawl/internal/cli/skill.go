package cli

import _ "embed"

//go:embed skill/build-trawl-plugin/SKILL.md
var pluginAuthoringSkill string

// SkillCmd prints the embedded canonical OpenTrawl SKILL.md document so agents
// and humans can inspect or install the current instructions directly from the
// binary without cloning the repository.
type SkillCmd struct {
	Plugins bool `help:"Print the standalone plugin authoring skill"`
}

func (c *SkillCmd) Run(r *Runtime) error {
	if c.Plugins {
		return r.output.WriteBundledAgentSkillMarkdown(pluginAuthoringSkill)
	}
	return r.output.WriteBundledAgentSkillMarkdown(canonicalOpenTrawlSkillMarkdown)
}
