package codex

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/codex/protocol"
	"github.com/JieWaZi/acp-go/pkg/skillcatalog"
)

// SessionSkills queries the existing app-server only when the host opens
// a skill picker. It neither changes skill roots nor starts a new thread.
func (c *Client) SessionSkills(ctx context.Context, id acp.SessionId) ([]skillcatalog.Skill, bool) {
	c.mu.Lock()
	s := c.sessions[id]
	if s == nil || c.checkReadyLocked() != nil {
		c.mu.Unlock()
		return nil, false
	}
	cwd := s.cwd
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var reply protocol.SkillsListResponse
	if err := c.request(ctx, protocol.MethodSkillsList, protocol.SkillsListParams{Cwds: []string{cwd}}, &reply); err != nil {
		return nil, false
	}
	c.mu.Lock()
	current := c.sessions[id] == s && c.checkReadyLocked() == nil
	c.mu.Unlock()
	if !current {
		return nil, false
	}
	for _, group := range reply.Data {
		if filepath.Clean(group.Cwd) != filepath.Clean(cwd) || group.Skills == nil {
			continue
		}
		var catalog skillcatalog.Catalog
		for _, skill := range group.Skills {
			if !skill.Enabled || strings.TrimSpace(skill.Path) == "" {
				continue
			}
			hint := skill.Description
			if short := value(skill.ShortDescription); short != "" {
				hint = short
			}
			if skill.Interface != nil && value(skill.Interface.ShortDescription) != "" {
				hint = *skill.Interface.ShortDescription
			}
			catalog.Add("$", skill.Name, hint)
		}
		return catalog.Skills(), true
	}
	return nil, false
}
