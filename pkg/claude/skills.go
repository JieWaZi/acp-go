package claude

import (
	"context"
	"slices"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/skillcatalog"
)

func terminalOnly(name string, terminal []string) bool {
	return name == "" || name == "exit" || name == "quit" || slices.Contains(terminal, name) || slices.Contains(terminal, "/"+name)
}

// SessionSkills uses system/init to distinguish skills from similarly named
// built-ins. A command list without that distinction cannot replace discovery.
func (c *Client) SessionSkills(ctx context.Context, id acp.SessionId) ([]skillcatalog.Skill, bool) {
	s, err := c.getSession(id)
	if err != nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || !s.open || s.closing || s.closed || s.fault != nil || s.init.Skills == nil {
		return nil, false
	}
	hints := make(map[string]string, len(s.initialization.Commands))
	for _, command := range s.initialization.Commands {
		if !command.Builtin {
			hints[strings.TrimPrefix(command.Name, "/")] = command.Description
		}
	}
	invocable := make(map[string]bool, len(s.init.SlashCommands))
	for _, raw := range s.init.SlashCommands {
		invocable[strings.TrimPrefix(raw, "/")] = true
	}
	var catalog skillcatalog.Catalog
	for _, raw := range s.init.Skills {
		name := strings.TrimPrefix(raw, "/")
		if (s.init.SlashCommands == nil || invocable[name]) && !terminalOnly(name, s.init.TerminalSlashCommands) {
			catalog.Add("/", name, hints[name])
		}
	}
	return catalog.Skills(), true
}
