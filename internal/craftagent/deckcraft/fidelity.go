package deckcraft

import (
	"archive/zip"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// maxLosses bounds what one refusal lists.
const maxLosses = 20

// Losses compares a presentation with a save of it that changed nothing on purpose, and says what the save
// lost: slides, texts, notes, pictures, charts with their data, animations and the rest of inventory.go.
// It counts parts it does not know, and names them so. Each loss names the slide, what it was and how many, never the content.
//
// It does not see how things look: positions, sizes, colours, fonts and text formatting are not compared.
// What the save added is no loss.
func Losses(ctx context.Context, base, saved []byte) ([]craftagent.Loss, error) {
	b, err := inspect(ctx, base)
	if err != nil {
		return nil, refusal(err)
	}
	s, err := inspect(ctx, saved)
	if err != nil {
		return nil, refusal(err)
	}
	return b.lost(s), nil
}

func (b *inventory) lost(s *inventory) []craftagent.Loss {
	if len(s.slides) != len(b.slides) {
		// Slides cannot be paired any more: say that, not a list of what follows from it.
		return []craftagent.Loss{{Part: "The presentation", Reason: fmt.Sprintf("has %s, the save has %d", count(kindSlide, len(b.slides)), len(s.slides))}}
	}
	losses := missing("The presentation", b.whole, s.whole)
	for i := range b.slides {
		losses = append(losses, missing("Slide "+strconv.Itoa(i+1), b.slides[i], s.slides[i])...)
	}
	return bounded(losses)
}

func bounded(losses []craftagent.Loss) []craftagent.Loss {
	if len(losses) > maxLosses {
		rest := len(losses) - maxLosses
		losses = append(losses[:maxLosses:maxLosses], craftagent.Loss{Part: "…", Reason: fmt.Sprintf("and %d more", rest)})
	}
	return losses
}

// samePackage reports whether two saves of the engine are the same but for the document's own properties. An
// inventory cannot tell: it knows neither a point's level nor which object holds a text.
func samePackage(ctx context.Context, x, y []byte) (bool, error) {
	a, err := openPackage(ctx, x)
	if err != nil {
		return false, err
	}
	b, err := openPackage(ctx, y)
	if err != nil {
		return false, err
	}
	own := func(name string, _ *zip.File) bool { return strings.HasPrefix(name, "docprops/") }
	maps.DeleteFunc(a.parts, own)
	maps.DeleteFunc(b.parts, own)
	if len(a.parts) != len(b.parts) {
		return false, nil
	}
	for name := range a.parts {
		if b.parts[name] == nil {
			return false, nil
		}
		p, err := a.hash(name)
		if err != nil {
			return false, err
		}
		q, err := b.hash(name)
		if err != nil || p != q {
			return false, err
		}
	}
	return true, nil
}

// loss is how many facts of one kind are gone.
type loss struct {
	kind  kind
	count int
}

// missingBy are the facts of base that saved no longer holds, by kind.
func missingBy(base, saved facts) []loss {
	counts := map[kind]int{}
	for f, n := range base {
		if d := n - saved[f]; d > 0 {
			counts[f.kind] += d
		}
	}
	losses := make([]loss, 0, len(counts))
	for k, n := range counts {
		losses = append(losses, loss{k, n})
	}
	slices.SortFunc(losses, func(a, b loss) int { return strings.Compare(a.kind.one, b.kind.one) })
	return losses
}

func missing(part string, base, saved facts) []craftagent.Loss {
	var losses []craftagent.Loss
	for _, l := range missingBy(base, saved) {
		losses = append(losses, craftagent.Loss{Part: part, Reason: "would lose " + count(l.kind, l.count)})
	}
	return losses
}

func count(k kind, n int) string {
	if n == 1 {
		return "1 " + k.one
	}
	return strconv.Itoa(n) + " " + k.many
}

// sorted are the relationships in the order of their ids, so a read never depends on the map.
func sorted(rels map[string]relation) []relation {
	ids := make([]string, 0, len(rels))
	for id := range rels {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]relation, 0, len(ids))
	for _, id := range ids {
		out = append(out, rels[id])
	}
	return out
}
