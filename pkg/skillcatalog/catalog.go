// Package skillcatalog discovers invocable native skills without opening a session.
package skillcatalog

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"unicode"

	acp "github.com/JieWaZi/acp-go-sdk"
)

// Skill is the public menu entry. Paths and instruction bodies stay local.
type Skill struct {
	// Name is the CLI token without the trigger.
	Name string
	// Description is a bounded, single-line hint.
	Description string
	// Invocation is the literal text the CLI accepts in a prompt.
	Invocation string
}

// Reader is optional. A reported empty list is authoritative, unlike an
// unavailable catalog (older CLI, closed session or missing capability).
type Reader interface {
	SessionSkills(context.Context, acp.SessionId) ([]Skill, bool)
}

const maxSkills = 512

var safeName = regexp.MustCompile(`^[\pL\pN_][\pL\pN_.:-]{0,159}$`)

// Catalog preserves the first occurrence so a nearer scope can shadow another.
type Catalog struct {
	// items maps invocation tokens to the first visible declaration.
	items map[string]Skill
}

// Add accepts a raw native name and its native prefix. Never splice arbitrary
// command arguments or control characters from workspace metadata into a prompt.
func (c *Catalog) Add(prefix, name, description string) {
	if len(c.items) >= maxSkills || (prefix != "/" && prefix != "$") || !safeName.MatchString(name) {
		return
	}
	token := prefix + name
	if _, known := c.items[token]; known {
		return
	}
	if c.items == nil {
		c.items = make(map[string]Skill)
	}
	description = strings.Join(strings.Fields(description), " ")
	var line strings.Builder
	for _, r := range description {
		if line.Len() >= 512 {
			break
		}
		if unicode.IsPrint(r) {
			line.WriteRune(r)
		}
	}
	c.items[token] = Skill{Name: name, Invocation: token, Description: line.String()}
}

// Skills returns a stable snapshot, independent of the underlying session.
func (c *Catalog) Skills() []Skill {
	result := make([]Skill, 0, len(c.items))
	for _, s := range c.items {
		result = append(result, s)
	}
	slices.SortFunc(result, func(a, b Skill) int { return strings.Compare(a.Name, b.Name) })
	return result
}
