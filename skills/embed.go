package skills

import "embed"

// FS embeds the AOTA Agent Skill (SKILL.md) into the binary.
//
//go:embed aota/SKILL.md
var FS embed.FS
