// Package chain reconstructs the causal graph around one anchor — an issue,
// a run, a routine, an assignment or an automation — in a single walk.
//
// Why it exists: "what caused what" is spread across two execution substrates
// that share no table. `pipeline_runs` is the routine substrate; `assignments`
// is the delegation substrate; `missions` (issues) sits above both and points
// at each with an untyped string. A UI that wants to draw the causal graph
// therefore has to stitch five calls together and hard-code the join rules,
// which means every client re-implements — and re-gets-wrong — the same
// pointer semantics.
//
// The design rule here is that a link is walked only if a column actually
// carries it. Where a link is missing from the schema, this package says so
// (Graph.Gaps, Node.Partial) rather than inferring one. An invented edge is
// worse than an admitted gap: a gap is a bug report, an invented edge is a
// wrong answer that looks authoritative.
package chain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// NodeKind enumerates the row types a chain node can stand for. Each maps to
// exactly one table, so a node's identity is (kind, primary key).
type NodeKind string

const (
	KindIssue      NodeKind = "issue"      // missions (rows carrying an identifier)
	KindRoutine    NodeKind = "routine"    // pipelines
	KindRun        NodeKind = "run"        // pipeline_runs
	KindAssignment NodeKind = "assignment" // assignments
	KindAgent      NodeKind = "agent"      // agents
	KindInbox      NodeKind = "inbox"      // inbox_items
	KindAutomation NodeKind = "automation" // automations
)

// EdgeKind is the relationship an edge asserts. Every kind below is backed by
// a real column; see the table in docs/api-reference/chains.mdx for the
// column behind each (from-kind, to-kind, edge-kind) triple.
type EdgeKind string

const (
	// EdgeTriggers: `from` caused `to` to come into existence or to start.
	EdgeTriggers EdgeKind = "triggers"
	// EdgeRuns: `from` is the definition, `to` is one execution of it.
	EdgeRuns EdgeKind = "runs"
	// EdgeExecutes: `from` is the actor carrying `to` out.
	EdgeExecutes EdgeKind = "executes"
	// EdgeProduces: `from` emitted `to` as a consequence.
	EdgeProduces EdgeKind = "produces"
	// EdgeRelates: an author-declared association with no causal direction
	// (mission_relations). Kept distinct so a client can style or drop it.
	EdgeRelates EdgeKind = "relates"
)

// Node is one row in the graph, flattened. Ref is the row's primary key; ID is
// the graph-wide key ("kind:ref") that Edge.From/Edge.To reference.
type Node struct {
	ID     string   `json:"id"`
	Kind   NodeKind `json:"kind"`
	Ref    string   `json:"ref"`
	Key    string   `json:"key,omitempty"` // human handle: issue identifier, routine slug, agent slug, inbox kind
	Label  string   `json:"label"`
	Status string   `json:"status,omitempty"`
	Depth  int      `json:"depth"`
	Anchor bool     `json:"anchor,omitempty"`

	// ChainDepth is pipeline_runs.chain_depth on a run node: how many COMPOSED
	// hops separate this run from whatever a human did. Distinct from Depth,
	// and deliberately named apart from it — Depth is a property of THIS QUERY
	// (hops from the anchor, so the same run reports different values depending
	// on where you started), while ChainDepth is a property of the RUN and is
	// the same whoever asks. A reader seeing chain_depth 3 knows they are
	// looking at a composed chain rather than a long walk.
	//
	// Zero on every other kind, and omitted on the wire, because no other table
	// carries it — an absent field is a smaller lie than a 0 that reads as
	// "started by a human".
	ChainDepth int `json:"chain_depth,omitempty"`

	// ChainOrigin is pipeline_runs.chain_origin on a run node: the id of the run
	// that STARTED the chain this run belongs to. It is the answer to "is this
	// run part of the chain I asked about, or merely next to it", and it is a
	// property of the RUN — the same value whoever asks, from whatever anchor —
	// in exactly the way ChainDepth is and Depth is not.
	//
	// It is carried because that question CANNOT be answered from the graph's
	// shape, and every attempt to has been wrong. A walk reaches a run's routine,
	// the routine reaches every run it has ever had, and a rule reaches every run
	// it has ever caused; the walker records an edge onto an already-seen node,
	// so one run arrives over `runs` from its routine AND over `triggers` from
	// the rule. A client filtering on the edge kind therefore keeps the routine's
	// entire history the moment a rule is involved — which is the common shape,
	// not an exotic one. The database has recorded the membership all along; this
	// field is the walk carrying it instead of asking the client to guess.
	//
	// Empty on every kind but run — no other table has the column — and empty on
	// a run written before migration 20260807160100 added it, which cannot be
	// backfilled: nothing else records what a finished run's chain was. An empty
	// value therefore means "not recorded", never "belongs to no chain", and a
	// reader that treats it as a mismatch will hide real runs. See
	// ChainIndex.HasUnrecordedRuns, which surfaces that same era at the index.
	ChainOrigin string `json:"chain_origin,omitempty"`

	// OccurredAt is WHEN THIS NODE HAPPENED, and EndedAt/DurationMS are how
	// long it took. All three are absent — never zero — on a kind that cannot
	// answer, and absent is a load-bearing answer: a zero timestamp renders as
	// 1970 and sorts to the top of every timeline, while a zero duration reads
	// as "it was instant". Both are confident lies about work whose time is
	// simply not recorded.
	//
	// Only three kinds carry time, because only three are EVENTS:
	//
	//   run        pipeline_runs.started_at (NOT NULL) and .ended_at. A run
	//              began and stopped; the wall clock between the two is the
	//              span. ended_at is NULL while the run is in flight, and then
	//              the duration is absent too — see spanMS for why the
	//              duration_ms COLUMN is not the number to report.
	//
	//   assignment assignments.started_at and .finished_at. Of the four
	//              timestamps on that table this is the only pair that names
	//              when the work happened on every row that did work.
	//              queued_at is stamped only when the crew budget was full, so
	//              NULL means "never waited" rather than "unknown", and on a
	//              row that did wait it names the moment work was BLOCKED.
	//              running_at is stamped only by the crew-slot CAS
	//              (internal/api/assignments_queue.go) and is NULL on every row
	//              the direct dispatch path started. created_at is when the
	//              work was REQUESTED — the gap to started_at is queue dwell,
	//              which belongs to the queue, not to the work. started_at is
	//              written by BOTH dispatch paths, so it is the one stamp every
	//              row that ran actually has.
	//
	//   inbox      inbox_items.created_at, which the writer stamps at the
	//              instant of the thing the item reports, so the row's creation
	//              IS the event. No span: resolved_at exists, but "how long a
	//              human took to answer" is a different measurement from "how
	//              long the work took", and one field name for both puts two
	//              incomparable bars on one axis.
	//
	// issue, routine, agent and automation carry NOTHING, although every one of
	// their tables has a created_at that would fill this field without
	// complaint. They are nouns, not events, and their creation time is a
	// different fact from "when this happened in this chain":
	// missions.created_at is when the issue was filed (the issue spans the
	// chain; the things that happened inside it are the runs and assignments,
	// which carry their own times), pipelines.created_at is when somebody wrote
	// the routine — possibly months before this chain — agents.created_at is
	// when the agent was hired, and automations.created_at is when the rule was
	// written, whereas when it FIRED is the started_at of the run it caused,
	// already on that run's node.
	//
	// Both instants are emitted in one normalised UTC form whatever syntax the
	// column held; see timing.go, which is where the three stored syntaxes are
	// enumerated.
	OccurredAt string `json:"occurred_at,omitempty"`
	EndedAt    string `json:"ended_at,omitempty"`
	// DurationMS is a pointer because 0 and absent are different answers: 0 is
	// a run that finished inside a millisecond, absent is a span that cannot be
	// derived. A plain int64 with omitempty would collapse them.
	DurationMS *int64 `json:"duration_ms,omitempty"`

	// Partial marks a node whose outward expansion is known to be incomplete,
	// with PartialReason naming why. Two causes, deliberately not separated:
	// a link the schema does not carry, and a boundary this walk declines to
	// cross. Both mean "there is more here and this response does not have
	// it", which is the only thing a caller can act on.
	Partial       bool   `json:"partial,omitempty"`
	PartialReason string `json:"partial_reason,omitempty"`
}

// Edge is a directed link between two materialised nodes. An edge is never
// emitted for an endpoint that was dropped by a cap — a dangling edge would
// read as a node the client failed to render.
type Edge struct {
	From string   `json:"from"`
	To   string   `json:"to"`
	Kind EdgeKind `json:"kind"`
}

// Gap records a link the product implies but the schema does not carry. It is
// returned unconditionally: a client drawing this graph needs to know which
// absences are "nothing happened" and which are "we cannot see it".
type Gap struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// Graph is the whole response. Nodes and Edges are in breadth-first discovery
// order, which is deterministic for a given database.
type Graph struct {
	Anchor      string `json:"anchor"`
	AnchorNode  string `json:"anchor_node"`
	MaxDepth    int    `json:"max_depth"`
	MaxNodes    int    `json:"max_nodes"`
	Nodes       []Node `json:"nodes"`
	Edges       []Edge `json:"edges"`
	Truncated   bool   `json:"truncated"`
	TruncatedBy string `json:"truncated_by,omitempty"` // "depth" | "nodes"
	Gaps        []Gap  `json:"gaps"`
}

// Options bound the walk. Zero values fall back to the defaults below.
type Options struct {
	MaxDepth int
	MaxNodes int

	// CanSeeInbox decides, per inbox item, whether the viewer may see it,
	// given the item's target_user_id and target_role (#2986). The API builds
	// it with the same rule as /inbox. Nil shows only untargeted items: a
	// caller that forgot to say who is looking must not see everyone's asks.
	CanSeeInbox func(targetUserID, targetRole string) bool
	// CanSeeInboxSource filters supported private source projections without
	// emitting a gap, count, or edge that announces the withheld source.
	// It runs after closing source rows so SQLite single-connection readers work.
	CanSeeInboxSource func(context.Context, string) (bool, error)
	// InboxTitle is the title of an inbox item as the viewer gets it in the inbox.
	// Nil keeps the stored one. Runs like CanSeeInboxSource.
	InboxTitle func(context.Context, string) (string, error)
	// CanReadAssignment decides whether the viewer may read what an assignment
	// asks for. One they may not read anchors nothing and otherwise stays in the
	// graph under a neutral label. Nil applies no audience. Runs like
	// CanSeeInboxSource, after the source rows are closed.
	CanReadAssignment func(context.Context, string) (bool, error)
	// Host-owned projection predicate over journal_entries aliased j. Filtering
	// precedes DISTINCT/fanout so hidden source events add no agent edge hint.
	JournalAudienceSQL  string
	JournalAudienceArgs []any
}

// Walk bounds. A chain is a debugging aid, not an export: the caps exist so a
// pathological fan-out (a routine with 10k runs) cannot turn one request into
// a table scan, and so the response stays something a UI can lay out.
const (
	DefaultMaxDepth = 4
	MaxMaxDepth     = 10
	DefaultMaxNodes = 200
	MaxMaxNodes     = 1000
)

// ErrAnchorNotFound means no row in this workspace matched the anchor. It is
// deliberately indistinguishable from "the row exists in another workspace":
// the caller gets one 404 either way, so chain lookup cannot be used to probe
// for identifiers in a tenant the caller cannot read.
var ErrAnchorNotFound = errors.New("chain: anchor not found in this workspace")

// KnownGaps are the links this walker cannot make because no column carries
// them. Verified against the schema, not assumed.
//
// Both entries are real holes in the data model rather than omissions here.
// They are surfaced instead of guessed because the plausible guesses are all
// wrong: an inbox item's source_id is polymorphic over waitpoint token /
// escalation id / run id and never a mission id, and matching an escalation to
// a run by crew and timestamp would produce confident nonsense the moment two
// runs overlap.
var KnownGaps = []Gap{
	{
		From:   "inbox",
		To:     "issue",
		Reason: "inbox_items has no mission/issue column on any kind — source_id is polymorphic over waitpoint token, escalation id and run id only — so an issue cannot reach the inbox items raised while it was worked, and an inbox item cannot name the issue it belongs to.",
	},
	{
		From:   "escalation",
		To:     "run",
		Reason: "escalations has neither a run nor a mission column (only crew_id, chat_id, from_agent_id), so an escalation cannot be attached to the run or issue that provoked it. Inbox items of kind 'escalation' are therefore chain leaves.",
	},
}

// clampOptions applies the defaults and the hard ceilings. Out-of-range values
// are clamped rather than rejected so a client that asks for depth=999 gets
// the deepest walk the server will do, with truncated=true telling it the
// answer is partial — which is more useful than a 400 it has to special-case.
func clampOptions(o Options) Options {
	if o.MaxDepth <= 0 {
		o.MaxDepth = DefaultMaxDepth
	}
	if o.MaxDepth > MaxMaxDepth {
		o.MaxDepth = MaxMaxDepth
	}
	if o.MaxNodes <= 0 {
		o.MaxNodes = DefaultMaxNodes
	}
	if o.MaxNodes > MaxMaxNodes {
		o.MaxNodes = MaxMaxNodes
	}
	return o
}

func nodeID(kind NodeKind, ref string) string { return string(kind) + ":" + ref }

// neighbour is one discovered node plus the edge that reaches it. The edge
// carries its own From/To because direction is a property of the relationship,
// not of which end the walk happened to start from: a run discovered from its
// routine and a routine discovered from its run must both yield routine→run.
type neighbour struct {
	node Node
	edge Edge
	// hidden marks a row the viewer may not see. collect drops it and counts
	// it, so the graph can say items were hidden without naming them.
	hidden bool
}

// walker holds the mutable state of one Walk. It is not safe for concurrent
// use and is never shared.
type walker struct {
	db          *sql.DB
	workspaceID string
	opt         Options

	nodes []Node
	edges []Edge
	// seen is the cycle guard. Keyed on node ID, so a row is materialised and
	// expanded at most once no matter how many edges reach it. Every cycle in
	// the data (a → b → a delegation loop, two issues that relate to each
	// other) terminates here rather than in a depth counter.
	seen     map[string]bool
	seenEdge map[string]bool

	truncated   bool
	truncatedBy string

	// hiddenInbox counts inbox rows withheld from this viewer.
	hiddenInbox int
}

// Walk resolves anchor to a row in workspaceID and returns the connected chain
// around it, bounded by opt.
//
// Every query is workspace-scoped. That is not defence in depth layered over a
// scoped entry point — it is the only fence there is, because the walk hops
// between tables on untyped string columns (pipeline_runs.triggered_by_id is a
// schedule id, a webhook id, a parent run id, or an issue identifier depending
// on triggered_via) and a value that collides across tenants would otherwise
// pull a foreign row into the graph.
func Walk(ctx context.Context, db *sql.DB, workspaceID, anchor string, opt Options) (*Graph, error) {
	if db == nil {
		return nil, errors.New("chain: nil database")
	}
	workspaceID = strings.TrimSpace(workspaceID)
	anchor = strings.TrimSpace(anchor)
	if workspaceID == "" {
		return nil, errors.New("chain: workspace required")
	}
	if anchor == "" {
		return nil, ErrAnchorNotFound
	}
	opt = clampOptions(opt)

	w := &walker{
		db:          db,
		workspaceID: workspaceID,
		opt:         opt,
		seen:        map[string]bool{},
		seenEdge:    map[string]bool{},
	}

	root, err := w.resolveAnchor(ctx, anchor)
	if err != nil {
		return nil, err
	}
	root.Anchor = true
	root.Depth = 0
	w.materialise(root)

	// Breadth-first so the depth recorded on a node is its true shortest
	// distance from the anchor, which is what a caller trims on.
	queue := []Node{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		neighbours, err := w.expand(ctx, cur)
		if err != nil {
			return nil, err
		}
		for _, nb := range neighbours {
			if w.seen[nb.node.ID] {
				// Already in the graph: the edge is still real and still
				// worth returning (this is how cycles and diamonds render),
				// but the node is not re-expanded.
				w.addEdge(nb.edge)
				continue
			}
			if cur.Depth+1 > w.opt.MaxDepth {
				w.markTruncated("depth")
				continue
			}
			if len(w.nodes) >= w.opt.MaxNodes {
				w.markTruncated("nodes")
				continue
			}
			nb.node.Depth = cur.Depth + 1
			w.materialise(nb.node)
			w.addEdge(nb.edge)
			queue = append(queue, nb.node)
		}
	}

	return &Graph{
		Anchor:      anchor,
		AnchorNode:  root.ID,
		MaxDepth:    w.opt.MaxDepth,
		MaxNodes:    w.opt.MaxNodes,
		Nodes:       w.nodes,
		Edges:       w.edges,
		Truncated:   w.truncated,
		TruncatedBy: w.truncatedBy,
		Gaps:        w.gaps(),
	}, nil
}

// gaps is KnownGaps plus, when the viewer's audience withheld anything, one
// entry saying so. It names no item: a hidden ask's title is exactly what the
// filter exists to keep back.
func (w *walker) gaps() []Gap {
	out := append([]Gap(nil), KnownGaps...)
	if w.hiddenInbox > 0 {
		out = append(out, Gap{
			From:   "inbox",
			To:     "viewer",
			Reason: "some inbox items in this chain are addressed to other people or roles and are not shown",
		})
	}
	return out
}

// canSeeInbox applies the viewer's audience to one inbox item.
func (w *walker) canSeeInbox(targetUserID, targetRole string) bool {
	if w.opt.CanSeeInbox == nil {
		return targetUserID == "" && targetRole == ""
	}
	return w.opt.CanSeeInbox(targetUserID, targetRole)
}

func (w *walker) materialise(n Node) {
	w.seen[n.ID] = true
	w.nodes = append(w.nodes, n)
}

func (w *walker) addEdge(e Edge) {
	// An edge whose endpoint was dropped by a cap must be dropped too —
	// otherwise the client sees a reference to a node that is not in the
	// response and has no way to tell that from a rendering bug of its own.
	if !w.seen[e.From] || !w.seen[e.To] {
		return
	}
	key := e.From + "\x00" + e.To + "\x00" + string(e.Kind)
	if w.seenEdge[key] {
		return
	}
	w.seenEdge[key] = true
	w.edges = append(w.edges, e)
}

// markTruncated records the FIRST cap that bit. First rather than last because
// it is the one that shaped the result: once the node cap has stopped the walk
// the depth cap is never reached, and reporting the later one would send the
// caller to raise the wrong limit.
func (w *walker) markTruncated(by string) {
	w.truncated = true
	if w.truncatedBy == "" {
		w.truncatedBy = by
	}
}

// fanOutLimit bounds a single neighbour query. The global node cap is what
// makes the response small; this is what keeps one routine with 50k runs from
// materialising 50k rows in Go before the cap discards them.
func (w *walker) fanOutLimit() int { return w.opt.MaxNodes + 1 }

func (w *walker) expand(ctx context.Context, n Node) ([]neighbour, error) {
	switch n.Kind {
	case KindIssue:
		return w.expandIssue(ctx, n)
	case KindRoutine:
		return w.expandRoutine(ctx, n)
	case KindRun:
		return w.expandRun(ctx, n)
	case KindAssignment:
		return w.expandAssignment(ctx, n)
	case KindInbox:
		return w.expandInbox(ctx, n)
	case KindAutomation:
		return w.expandAutomation(ctx, n)
	case KindAgent:
		// Deliberate leaf — see issueNode/agentNode for the reason carried to
		// the client.
		return nil, nil
	default:
		return nil, fmt.Errorf("chain: unknown node kind %q", n.Kind)
	}
}
