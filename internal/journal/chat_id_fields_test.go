package journal

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// notInTheJournal are the fields that hold the id of a chat in an object nobody
// but the readers of the chat or the host itself gets, or whose value is not one
// after all. The reason is the value.
var notInTheJournal = map[string]string{
	"api/assignments_run.go id":                                    "the id of an issue, which the request calls a chat",
	"api/assignments_run.go mission_id":                            "the id of an issue, which the request calls a chat",
	"api/member_navigation.go chat":                                "whether the person has a chat at all",
	"backup/page_question_holds.go page_question_holds.chat_id":    "a table of the backup",
	"../cmd/crewship/cmd_seed_dataset_chat_kinds.go session_id":    "a message of the demo sent to the server",
	"../cmd/crewship/cmd_seed_dataset_inbox_actions.go session_id": "a message of the demo sent to the server",
	"../cmd/crewship/cmd_seed_dataset_ops.go session_id":           "a message of the demo sent to the server",
	"../cmd/crewship/cmd_seed_dataset_sheet.go session_id":         "a message of the demo sent to the server",
	"../cmd/crewship/cmd_seed_dataset_tool_gate.go session_id":     "a message of the demo sent to the server",
	"cli/websocket.go session_id":                                  "what the command line tool sends to the server",
	"orchestrator/orchestrator_run_conv.go session_id":             "conversation.compacted, one of SessionIsChatTypes",
	"ws/chat_queue.go session_id":                                  "sent to the channel of the chat",
	"ws/client.go session_id":                                      "sent to the channel of the chat",
	"ws/run_state.go session_id":                                   "sent to the channel of the chat",
	"ws/send_dedupe.go session_id":                                 "sent to the channel of the chat",
	"backup/remap_chat_attachment_paths.go []":                     "a table of old and new paths while a backup is restored",
	"database/restore_snapshot_files.go []":                        "a table of the files on the disk while a snapshot is restored",
	"server/metrics_domain_work.go []":                             "a number of running chats",
	"askforms/render.go [i]":                                       "the text of a message in the chat itself",
	"sidecar/issue.go author_chat_id":                              "a request to the host",
	"sidecar/pipelines.go author_chat_id":                          "a request to the host",
}

var chatIDName = regexp.MustCompile(`^(chat|chatID|chatId|ChatID|chatKey|currentChat|[A-Za-z]*(ChatID|ChatId|_chat_id))$`)

// An entry of the journal and a broadcast to the workspace reach people who may
// not read the chat they come from. Every field that takes the id of a chat is
// therefore in ChatIDFields, which is what takes it out for them.
func TestChatIDFieldsAreListed(t *testing.T) {
	used, files, names := map[string]bool{}, map[string]*ast.File{}, map[string]string{}
	for _, root := range []string{"..", "../../cmd/crewship"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			files[strings.TrimPrefix(filepath.ToSlash(path), "../")] = file
			namedFields(file, names)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for where, file := range files {
		for _, field := range chatIDFieldsOf(file, names) {
			// session_id is a chat in SessionIsChatTypes only.
			if field != "session_id" && slices.Contains(ChatIDFields, field) {
				continue
			}
			if key := where + " " + field; notInTheJournal[key] != "" {
				used[key] = true
			} else {
				t.Errorf("%s puts the id of a chat into %q. Add it to journal.ChatIDFields, or say in notInTheJournal why nobody else gets it.", where, field)
			}
		}
	}
	for key := range notInTheJournal {
		if !used[key] {
			t.Errorf("%s is not there any more; take it out of notInTheJournal", key)
		}
	}
}

// namedFields adds the texts that file gives a name to, since a field can be
// written by its name.
func namedFields(file *ast.File, names map[string]string) {
	for _, decl := range file.Decls {
		group, _ := decl.(*ast.GenDecl)
		if group == nil || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				if i < len(value.Values) {
					if s, ok := stringLiteral(value.Values[i]); ok {
						names[name.Name] = s
					}
				}
			}
		}
	}
}

// chatIDFieldsOf returns the fields of the maps in file that take the id of a
// chat. A field whose name is only known at run time is given as it is written. Answers to the person who asked and messages to the chat itself are not
// looked at.
func chatIDFieldsOf(file ast.Node, names map[string]string) (fields []string) {
	fieldName := func(e ast.Expr) string {
		if s, ok := stringLiteral(e); ok {
			return s
		}
		name := ""
		switch e := e.(type) {
		case *ast.Ident:
			name = e.Name
		case *ast.SelectorExpr:
			name = e.Sel.Name
		}
		if s, ok := names[name]; ok {
			return s
		}
		return "[" + name + "]"
	}
	var walk func(n ast.Node, path string)
	walk = func(n ast.Node, path string) {
		ast.Inspect(n, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				// WithRoutineChat puts its last argument into the field it is given.
				if len(n.Args) == 3 && calledName(n) == "WithRoutineChat" && isChatID(n.Args[2]) {
					fields = append(fields, path+fieldName(n.Args[1]))
				}
				return !answersTheReader(n)
			case *ast.CompositeLit:
				if _, isMap := n.Type.(*ast.MapType); !isMap {
					return true
				}
				for _, element := range n.Elts {
					pair, _ := element.(*ast.KeyValueExpr)
					if pair == nil {
						continue
					}
					name := fieldName(pair.Key)
					if isChatID(pair.Value) {
						fields = append(fields, path+name)
					}
					walk(pair.Value, path+name+".")
				}
				return false
			case *ast.AssignStmt:
				if len(n.Lhs) != 1 || len(n.Rhs) != 1 {
					return true
				}
				index, _ := n.Lhs[0].(*ast.IndexExpr)
				if index == nil {
					return true
				}
				name := fieldName(index.Index)
				if isChatID(n.Rhs[0]) {
					fields = append(fields, name)
				}
				walk(n.Rhs[0], name+".")
				return false
			}
			return true
		})
	}
	walk(file, "")
	return fields
}

func stringLiteral(e ast.Expr) (string, bool) {
	literal, _ := e.(*ast.BasicLit)
	if literal == nil || literal.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(literal.Value)
	return s, err == nil
}

// isChatID reports whether the value is the id of a chat or text with one in it,
// such as an address.
func isChatID(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return chatIDName.MatchString(e.Name)
	case *ast.SelectorExpr:
		owner, _ := e.X.(*ast.Ident)
		return chatIDName.MatchString(e.Sel.Name) || e.Sel.Name == "ID" && owner != nil && chatIDName.MatchString(owner.Name) ||
			e.Sel.Name == "String" && isChatID(e.X)
	case *ast.ParenExpr:
		return isChatID(e.X)
	case *ast.StarExpr:
		return isChatID(e.X)
	case *ast.BinaryExpr:
		return e.Op == token.ADD && (isChatID(e.X) || isChatID(e.Y))
	case *ast.CallExpr:
		return slices.ContainsFunc(e.Args, isChatID)
	}
	return false
}

func calledName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// answersTheReader is a call that hands its arguments to the person who made the
// request, or to the people connected to the chat.
func answersTheReader(call *ast.CallExpr) bool {
	name := calledName(call)
	if name == "writeJSON" {
		return true
	}
	if !strings.Contains(strings.ToLower(name), "broadcastchannel") {
		return false
	}
	return slices.ContainsFunc(call.Args, func(e ast.Expr) bool {
		channel, _ := stringLiteral(e)
		return channel == "session" || channel == "user"
	})
}

// The search above finds what it is there for.
func TestChatIDFieldsOfFindsThem(t *testing.T) {
	source := `package p
const Key = "by_name"
func f() {
	emit(Entry{Payload: map[string]any{"new_field": req.ChatID, "n": 1, "link": "/chat?session=" + chatID,
		"nested": map[string]string{"inner": chat.ID}}})
	id, err := emit(Entry{Refs: map[string]any{"assigned": req.ChatID}})
	refs["later"] = body.ChatID
	refs[p.Key] = body.ChatID
	refs[at] = body.ChatID
	ctx = journal.WithRoutineChat(ctx, "by_call", chat)
	hub.BroadcastWorkspace(ws, "x", map[string]string{"told": rn.ChatID})
	writeJSON(w, 200, map[string]string{"answer": chatID})
	hub.BroadcastChannel("session", chatID, "x", map[string]string{"mine": chatID})
	log(map[string]any{"has_chat": chatID != ""})
}`
	file, err := parser.ParseFile(token.NewFileSet(), "p.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	namedFields(file, names)
	if got, want := chatIDFieldsOf(file, names), []string{"new_field", "link", "nested.inner", "assigned", "later", "by_name", "[at]", "by_call", "told"}; !slices.Equal(got, want) {
		t.Fatalf("found %q, want %q", got, want)
	}
}

// No kind of entry keeps the id of the chat in a listed field, and everything
// that was stored stays as it was.
func TestWithholdTextLeavesOutEveryChatID(t *testing.T) {
	for _, field := range ChatIDFields {
		named := func() map[string]any {
			name, inner, nested := strings.Cut(field, ".")
			if nested {
				return map[string]any{name: map[string]any{inner: "secret-chat"}, "run_id": "r"}
			}
			return map[string]any{name: "secret-chat", "run_id": "r"}
		}
		if got := ChatIDs(EntryConversationCompacted, named()); !slices.Equal(got, []string{"secret-chat"}) {
			t.Errorf("%s names %q", field, got)
		}
		for _, kind := range AllEntryTypes {
			e := Entry{Type: kind, Payload: named(), Refs: named()}
			// Elsewhere it is the session of a command line tool, which stays. A
			// command is described anew without anything of the kind.
			kept := field == "session_id" && !slices.Contains(SessionIsChatTypes, kind) && kind != EntryExecCommand
			raw, err := json.Marshal(WithholdText(e))
			if err != nil || strings.Contains(string(raw), "secret-chat") != kept {
				t.Errorf("%s with %s: %s %v, want it kept %t", kind, field, raw, err, kept)
			}
			if len(e.Payload) != 2 || len(e.Refs) != 2 {
				t.Errorf("%s: the stored entry changed", kind)
			}
		}
	}
}
