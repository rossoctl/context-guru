package proxyapp

import (
	"os"

	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/proxy"
)

// claudeReader gives the Claude Code settings reader in local mode (#1629). A hosted proxy gets
// none: it serves other people's sessions, not the user's own. The library does the reading and
// the 5-minute gate.
func claudeReader(local bool) *compactionpoint.ClaudeReader {
	if !local {
		return nil
	}
	home, _ := os.UserHomeDir() // no home: the library reads env and managed files only
	return proxy.NewClaudeReader(os.Getenv, home)
}

// bobCompactAtStart and codexCompactAtStart read Bob's and Codex's settings once, in local mode
// (#963). A hosted proxy reads nothing.
func bobCompactAtStart(local bool) compactionpoint.Bob {
	if !local {
		return compactionpoint.Bob{}
	}
	home, _ := os.UserHomeDir()
	return proxy.ReadBobCompact(os.Getenv, home)
}

func codexCompactAtStart(local bool) compactionpoint.Codex {
	if !local {
		return compactionpoint.Codex{}
	}
	home, _ := os.UserHomeDir()
	return proxy.ReadCodexCompact(os.Getenv, home)
}
