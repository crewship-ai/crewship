package orchestrator

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/provider"
)

// A launch used to read agent and crew memory with one container exec per file
// or listing, about 15 of them and nearly all of the prompt phase. The batch
// reads the same paths in one exec, plus a second one only for daily logs that
// had to be picked from a listing.
//
// It sits behind readContainerFile and listContainerDir: the block builders
// ask for the same paths as before and cannot tell the difference. A path the
// batch does not hold falls through to its own exec. That covers a file over
// the limits, an image without base64 and any malformed response: an agent
// that starts slower is better than one that starts with part of its memory.

const (
	// memoryBatchMaxFile and memoryBatchMaxTotal bound what one exec returns:
	// bytes of one file, and encoded bytes of the whole response.
	memoryBatchMaxFile  = 256 << 10
	memoryBatchMaxTotal = 1 << 20
)

// memoryBatchScript prints the listing of the first $3 paths and the content
// of the others. Paths are arguments, never part of the script.
//
// One frame per path, in order: "<number> <state> <length>\n<data>\n", and
// "end <count>\n" last. The data is base64, so no file can imitate a frame, and
// it is complete in a variable before its length is printed, so a file that
// changes meanwhile cannot shift the frames. Inside the encoding the exit
// status of ls or cat follows the output.
//
// Only regular files are read (through symlinks, like cat): a FIFO or a device
// would not end. Needs sh, ls, cat, wc and base64, all without options beyond
// POSIX.
const memoryBatchScript = `exec 2>/dev/null
max=$1 left=$2 dirs=$3
shift 3
i=0
for p in "$@"; do
	i=$((i + 1)) state=ok data=
	if [ "$i" -le "$dirs" ]; then
		data=$({ ls -1 "$p"; echo ":$?"; } | base64) || exit 1
	elif [ ! -f "$p" ]; then
		state=absent
	elif ! n=$(wc -c < "$p"); then
		state=absent
	elif [ "$n" -gt "$max" ] || [ "$n" -gt "$left" ]; then
		state=large
	else
		data=$({ cat "$p"; echo ":$?"; } | base64) || exit 1
	fi
	if [ "${#data}" -gt "$left" ] || [ "${#data}" -gt $((max * 2)) ]; then
		state=large data=
	fi
	left=$((left - ${#data}))
	printf '%s %s %s\n%s\n' "$i" "$state" "${#data}" "$data"
done
echo "end $i"
`

// memoryBatch holds what the batch read. Entries are keyed by container path.
type memoryBatch struct {
	files map[string]string        // raw content; "" when absent or unreadable
	dirs  map[string]memoryListing // listing, or why there is none
}

type memoryListing struct {
	out string
	err error
}

type memoryBatchKey struct{}

func memoryBatchFrom(ctx context.Context) *memoryBatch {
	b, _ := ctx.Value(memoryBatchKey{}).(*memoryBatch)
	return b
}

func (b *memoryBatch) file(p string) (string, bool) {
	if b == nil {
		return "", false
	}
	raw, ok := b.files[p]
	return raw, ok
}

func (b *memoryBatch) dir(p string) (memoryListing, bool) {
	if b == nil {
		return memoryListing{}, false
	}
	l, ok := b.dirs[p]
	return l, ok
}

// withMemoryBatch reads everything buildMemoryContext will ask for and returns
// a context that serves it. The conditions mirror the block builders; a path
// missed here costs an exec, a path too many is read and not used.
func (o *Orchestrator) withMemoryBatch(ctx context.Context, req AgentRunRequest, today string) context.Context {
	if req.ContainerID == "" {
		return ctx
	}
	agentDir := path.Join("/crew", "agents", req.AgentSlug, ".memory")
	crewDir := memory.ContainerCrewMemoryRoot
	dirs := []string{path.Join(agentDir, "daily")}
	files := []string{
		path.Join(agentDir, "AGENT.md"),
		path.Join(agentDir, "BRIEF.md"),
		path.Join(agentDir, "pins.md"),
		personaContainerPath(req.AgentSlug),
	}
	if req.CrewID != "" {
		dirs = append(dirs, path.Join(crewDir, "daily"))
		files = append(files, path.Join(crewDir, "CREW.md"), crewPersonaContainerPath())
		if req.CrewSlug != "" {
			files = append(files, path.Join(memory.ContainerCrewTopicsDir(req.CrewSlug), "pins.md"))
		}
		if isLeadRole(req.AgentRole) {
			files = append(files, path.Join(crewDir, "lessons.md"))
		}
	}
	// An agent that worked yesterday needs no second exec, and neither does
	// one without a daily directory, where these two are the fallback.
	if t, err := time.Parse("2006-01-02", today); err == nil {
		for _, dir := range dirs {
			files = append(files, path.Join(dir, today+".md"), path.Join(dir, t.AddDate(0, 0, -1).Format("2006-01-02")+".md"))
		}
	}
	if !strings.EqualFold(req.ChatVisibility, "group") && o.canPersonalize(ctx, req) {
		if slug := memory.UserSlug(req.OpenedByUserID, req.WorkspaceID); slug != "" {
			files = append(files, peerCardContainerPath(req.AgentSlug, slug))
			o.mu.RLock()
			hostModel := o.userModelReader != nil
			o.mu.RUnlock()
			if !hostModel {
				files = append(files, userModelContainerPath(slug))
			}
		}
	}

	batch := &memoryBatch{files: map[string]string{}, dirs: map[string]memoryListing{}}
	if err := o.readMemoryBatch(ctx, req.ContainerID, batch, dirs, files); err != nil {
		o.loggerForRun(req).Warn("memory batch read failed, reading files one by one", "agent", req.AgentSlug, "error", err)
		return ctx
	}
	ctx = context.WithValue(ctx, memoryBatchKey{}, batch)

	var picked []string
	for _, dir := range dirs {
		if _, ok := batch.dir(dir); !ok {
			continue
		}
		window := o.resolveDailyWindow(ctx, req.ContainerID, dir, today)
		if window.prior == "" {
			continue
		}
		p := path.Join(dir, window.prior+".md")
		// Yesterday's log over the limits stays with its own exec.
		if _, ok := batch.file(p); !ok && !slices.Contains(files, p) {
			picked = append(picked, p)
		}
	}
	if len(picked) > 0 {
		if err := o.readMemoryBatch(ctx, req.ContainerID, batch, nil, picked); err != nil {
			o.loggerForRun(req).Warn("memory batch read failed, reading daily logs one by one", "agent", req.AgentSlug, "error", err)
		}
	}
	return ctx
}

// readMemoryBatch runs the script once and adds its result to batch, all of it
// or, on any error, nothing.
func (o *Orchestrator) readMemoryBatch(ctx context.Context, containerID string, batch *memoryBatch, dirs, files []string) error {
	defer promptTimingsFrom(ctx).memoryRead(time.Now())
	ctx, cancel := context.WithTimeout(ctx, memoryReadTimeout)
	defer cancel()
	paths := append(append([]string{}, dirs...), files...)
	result, err := o.container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerID,
		Cmd: append([]string{"sh", "-c", memoryBatchScript, "crewship-memory",
			strconv.Itoa(memoryBatchMaxFile), strconv.Itoa(memoryBatchMaxTotal), strconv.Itoa(len(dirs))}, paths...),
		User: "1001:1001",
	})
	if err != nil {
		return fmt.Errorf("exec memory batch: %w", err)
	}
	if result == nil || result.Reader == nil {
		return errors.New("exec memory batch: no output stream")
	}
	defer result.Reader.Close()
	defer context.AfterFunc(ctx, func() { _ = result.Reader.Close() })()
	// Room for the frame lines on top of the data.
	limit := int64(memoryBatchMaxTotal + 64*(len(paths)+1))
	out, err := io.ReadAll(io.LimitReader(result.Reader, limit+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("read memory batch: %w", err)
	}
	if int64(len(out)) > limit {
		return errors.New("memory batch exceeds its size limit")
	}
	frames, err := parseMemoryBatch(out, len(paths))
	if err != nil {
		return err
	}
	// The end frame is the script's last output, so the exit status would add
	// nothing.
	for i, f := range frames {
		switch {
		case f.state == "large": // left to its own exec
		case i < len(dirs):
			l := memoryListing{out: f.data}
			if f.status != 0 {
				l = memoryListing{err: fmt.Errorf("list %s: exited %d", paths[i], f.status)}
			}
			batch.dirs[paths[i]] = l
		case f.status != 0:
			batch.files[paths[i]] = ""
		default:
			batch.files[paths[i]] = f.data
		}
	}
	return nil
}

type memoryFrame struct {
	state  string
	data   string
	status int // of ls or cat
}

// parseMemoryBatch accepts exactly the frames 1..want and the end frame.
func parseMemoryBatch(out []byte, want int) ([]memoryFrame, error) {
	frames := make([]memoryFrame, 0, want)
	for i := 1; i <= want; i++ {
		line, rest, ok := bytes.Cut(out, []byte("\n"))
		head := strings.Split(string(line), " ")
		if !ok || len(head) != 3 || head[0] != strconv.Itoa(i) {
			return nil, fmt.Errorf("memory batch: malformed frame %d of %d", i, want)
		}
		size, err := strconv.Atoi(head[2])
		if err != nil || size < 0 || size >= len(rest) || rest[size] != '\n' {
			return nil, fmt.Errorf("memory batch: frame %d of %d is cut off", i, want)
		}
		f := memoryFrame{state: head[1]}
		switch {
		case f.state == "ok":
			if f.data, f.status, err = decodeMemoryFrame(rest[:size]); err != nil {
				return nil, fmt.Errorf("memory batch: frame %d of %d: %w", i, want, err)
			}
		case (f.state == "absent" || f.state == "large") && size == 0:
		default:
			return nil, fmt.Errorf("memory batch: frame %d of %d has an unknown state", i, want)
		}
		frames = append(frames, f)
		out = rest[size+1:]
	}
	if string(out) != fmt.Sprintf("end %d\n", want) {
		return nil, errors.New("memory batch: missing end")
	}
	return frames, nil
}

// decodeMemoryFrame splits "<output>:<exit status>\n". The status is always
// the last thing written, whatever the output contains.
func decodeMemoryFrame(encoded []byte) (string, int, error) {
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(encoded)))
	n, err := base64.StdEncoding.Decode(raw, encoded)
	if err != nil {
		return "", 0, err
	}
	body, ok := bytes.CutSuffix(raw[:n], []byte("\n"))
	colon := bytes.LastIndexByte(body, ':')
	if !ok || colon < 0 {
		return "", 0, errors.New("no exit status")
	}
	status, err := strconv.ParseUint(string(body[colon+1:]), 10, 8)
	if err != nil {
		return "", 0, errors.New("invalid exit status")
	}
	return string(body[:colon]), int(status), nil
}
