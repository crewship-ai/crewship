package sheetresults

import (
	"io"
	"strings"
)

// UnknownFunction is a formula and a function it calls.
type UnknownFunction struct{ Cell, Name string }

// UnknownFunctions finds the formulas that call a function known rejects,
// although the file holds a result for them: a macro, an add-in, another
// program. The engine answers #NAME? for one as soon as it calculates, so its
// result lasts only until the first change. A formula whose result is #NAME?
// already is not one of them.
func UnknownFunctions(file []byte, known func(name string) bool) ([]UnknownFunction, error) {
	return calling(file, known, false)
}

// Calling returns a test for the cells whose formula calls a function named
// picks, whatever result the file holds: itself, given as a value, or through
// defined names over any number of steps. Every cell an array formula fills is
// one of them.
func Calling(file []byte, named func(name string) bool) (func(sheet, ref string) bool, error) {
	found, err := calling(file, func(name string) bool { return !named(name) }, true)
	if err != nil {
		return nil, err
	}
	cells := make(map[string]bool, len(found))
	for _, f := range found {
		cells[f.Cell] = true
	}
	return func(sheet, ref string) bool { return len(cells) > 0 && cells[cellName(sheet, ref)] }, nil
}

func calling(file []byte, known func(name string) bool, every bool) ([]UnknownFunction, error) {
	book, err := openBook(file)
	if err != nil {
		return nil, err
	}
	var out []UnknownFunction
	lambdas := map[string]bool{}
	for _, name := range book.names {
		upper := strings.ToUpper(name.text)
		if strings.HasPrefix(strings.TrimPrefix(upper, "_XLFN."), "LAMBDA(") {
			lambdas[strings.ToUpper(name.name)] = true
		}
	}
	calls := func(text string) string {
		found, read := words(text)
		if every {
			for _, name := range read {
				if len(name) > len(functionValue) && strings.EqualFold(name[:len(functionValue)], functionValue) {
					found = append(found, name[len(functionValue):])
				}
			}
		}
		for _, name := range found {
			upper := strings.ToUpper(name)
			if !strings.HasPrefix(upper, "_XLPM.") && !lambdas[upper] && !known(name) {
				return name
			}
		}
		return ""
	}
	// What a defined name calls, a formula that reads it calls too.
	named := map[string]string{}
	for _, name := range book.names {
		if function := calls(name.text); function != "" {
			named[strings.ToUpper(name.name)] = function
		}
	}
	if every {
		// And what a name calls through another one.
		readers := map[string][]string{}
		var next []string
		for _, name := range book.names {
			key := strings.ToUpper(name.name)
			if named[key] != "" {
				next = append(next, key)
			}
			called, read := words(name.text)
			for _, word := range append(called, read...) {
				word = strings.ToUpper(word)
				readers[word] = append(readers[word], key)
			}
		}
		for len(next) > 0 {
			key := next[len(next)-1]
			next = next[:len(next)-1]
			for _, reader := range readers[key] {
				if named[reader] == "" { // each once, so a circle ends
					named[reader] = named[key]
					next = append(next, reader)
				}
			}
			delete(readers, key)
		}
	}
	unknown := func(text string) string {
		if function := calls(text); function != "" || len(named) == 0 {
			return function
		}
		called, read := words(text)
		for _, name := range append(called, read...) {
			if function := named[strings.ToUpper(name)]; function != "" {
				return function
			}
		}
		return ""
	}
	for _, sheet := range book.sheets {
		shared := map[string]string{}
		var arrays arrayAreas
		err := walk(sheet.part, io.Discard, func(ref string, c cellXML) (Value, bool) {
			column, row, _ := position(ref)
			if !c.formula {
				if every && arrays.cover(column, row) {
					out = append(out, UnknownFunction{Cell: cellName(sheet.name, ref)})
				}
				return Value{}, false
			}
			function := unknown(c.text)
			if attribute(c.formulaTag, "t") == "shared" {
				group := attribute(c.formulaTag, "si")
				if c.text != "" {
					shared[group] = function
				} else {
					function = shared[group]
				}
			}
			if function == "" || !every && c.unnamed() {
				return Value{}, false
			}
			if a, ok := parseArea(c.array); ok && attribute(c.formulaTag, "t") == "array" {
				arrays.add(a, row)
			}
			out = append(out, UnknownFunction{cellName(sheet.name, ref), function})
			return Value{}, false
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// functionValue is how a file spells a function given as a value: MAP(A1:A3,_xleta.SUM).
const functionValue = "_xleta."

// unnamed reports that the stored result is #NAME?.
func (c cellXML) unnamed() bool { return c.kind == "e" && c.value == "#NAME?" }

// Calls lists the functions a formula calls, as it spells them.
func Calls(formula string) []string {
	called, _ := words(formula)
	return called
}

// words lists the functions a formula calls and the other words in it, among
// them the names it reads. Texts, quoted sheet names and anything in brackets
// are left out.
func words(text string) (called, read []string) {
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == '"' || c == '\'':
			_, rest, ok := quoted(text[i:])
			if !ok {
				return called, read
			}
			i = len(text) - len(rest)
		case c == '[':
			depth := 0
			for ; i < len(text); i++ {
				if text[i] == '\'' { // escapes the next character
					i++
				} else if text[i] == '[' {
					depth++
				} else if text[i] == ']' {
					if depth--; depth == 0 {
						i++
						break
					}
				}
			}
		case wordByte(c):
			word := nextWord(text[i:])
			if i += len(word); i < len(text) && text[i] == '(' {
				called = append(called, word)
			} else {
				read = append(read, word)
			}
		default:
			i++
		}
	}
	return called, read
}
