package api

import (
	"archive/zip"
	_ "embed"
	"encoding/xml"
	"io"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// craftComputedFunctionList mirrors the functions the pinned GridCraft engine calculates
// itself, one per line (tools/craft-components/candidate/patches/gridcraft-wasi.patch, package_edit.rs,
// computed_function_names). Functions the engine lacks, holds from the file, or only stands
// in for (WEBSERVICE, FILTERXML, the CUBE functions, INFO) are not listed. The engine's test
// computed_function_names_match_the_server_mirror pins the same SHA-256
// (craftComputedFunctionsSHA256); a change of either side has to change both.
//
//go:embed craft_workbook_computed_functions.txt
var craftComputedFunctionList string

const craftComputedFunctionsSHA256 = "f3cd9a141d391752b153788663c808bffd04e7b62c5a1f2fea088dc6f512ff94"

var craftComputedFunctions = craftFunctionSet(craftComputedFunctionList)

// craftExcelFunctionList mirrors EXCEL_FUNCTIONS of the pinned GridCraft engine
// (crates/calc/src/held.rs in tools/craft-components/patches/gridcraft-wasi.patch): of those
// it does not calculate, it keeps the result a file brings. TestCraftExcelFunctionsMirrorTheEngine
// compares the two.
//
//go:embed craft_workbook_excel_functions.txt
var craftExcelFunctionList string

const craftExcelFunctionsSHA256 = "3575cf2257a484e984ba670985c19ed8be9d40f0546e977a53c6eb1bf730d8d4"

var craftExcelFunctions = craftFunctionSet(craftExcelFunctionList)

func craftFunctionSet(list string) map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Split(strings.TrimSpace(list), "\n") {
		out[name] = true
	}
	return out
}

// craftKnownFunction says whether the engine has a result for a formula that calls name,
// its own or the one the file brings. It answers #NAME? for any other function: a macro, an
// add-in, another program, a typing mistake.
func craftKnownFunction(name string) bool {
	if craftComputedFunction(name) {
		return true
	}
	switch name = craftFunctionName(name); name {
	case "SINGLE", "ANCHORARRAY": // how a file spells the operators @ and #
		return true
	case "__XLUDF.DUMMYFUNCTION": // Google Sheets stores the result beside it, in an IFERROR
		return true
	}
	return craftExcelFunctions[name] || strings.HasPrefix(name, "_XLPM.")
}

// CraftFormulaKnown says whether every function a formula calls is a known one.
func CraftFormulaKnown(text string, _ bool) bool {
	for _, name := range sheetresults.Calls(text) {
		if !craftKnownFunction(name) {
			return false
		}
	}
	return true
}

// CraftFunctionUnsure says whether the engine's answer for a function cannot be told
// from a wrong one. It reads a report for GETPIVOTDATA where it can and answers #REF!
// where it cannot, which is also what Excel says about an item that is not there.
func CraftFunctionUnsure(name string) bool { return craftFunctionName(name) == "GETPIVOTDATA" }

// craftFormulaCacheErrors are the errors a formula's cached result may hold when it changes.
// #NAME? is left out: an unchanged formula that turns into it calls something Excel has and
// the engine lacks. #GETTING_DATA, #SPILL!, #CALC! and GridCraft's own errors stay refused.
var craftFormulaCacheErrors = map[string]bool{
	"#NULL!": true, "#DIV/0!": true, "#VALUE!": true, "#REF!": true, "#NUM!": true, "#N/A": true,
}

// craftComputedFunction says whether the engine calculates the function a formula spells
// as name (any case, with or without the _xlfn. and _xlws. prefixes Excel writes).
func craftComputedFunction(name string) bool { return craftComputedFunctions[craftFunctionName(name)] }

func craftFunctionName(name string) string {
	name = strings.ToUpper(name)
	for {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(name, "_XLFN."), "_XLWS.")
		if trimmed == name {
			return name
		}
		name = trimmed
	}
}

// CraftFormulaComputed says whether a recalculation of formula (its file text, without
// "=") can be trusted to replace the result the file holds: every function it calls is one
// the engine calculates, it calls no expression result, and when it reads a defined name,
// namesComputed says every defined name of the workbook passes the same test.
//
// A cached value in a valid shape is no proof that anything was calculated. The server does
// not run the formula; it accepts a new cached result only where the engine, which does,
// would have written one. Anything this scanner does not recognize counts as untrusted, so
// such a cell keeps its cached bytes.
func CraftFormulaComputed(text string, namesComputed bool) bool {
	previous := byte(0) // the last character that is not a space, outside literals
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '"' || c == '\'':
			// A string literal, or a quoted sheet name; a doubled quote escapes itself.
			j := i + 1
			for {
				if j >= len(text) {
					return false
				}
				if text[j] == c {
					if j+1 < len(text) && text[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			i = j + 1
		case c == '[':
			// A structured reference or an external workbook index. Inside it, an
			// apostrophe escapes the next character.
			depth := 0
			j := i
			for ; j < len(text); j++ {
				switch text[j] {
				case '\'':
					j++
				case '[':
					depth++
				case ']':
					depth--
				}
				if depth == 0 {
					break
				}
			}
			if depth != 0 {
				return false
			}
			i = j + 1
		case c == '#':
			// An error literal (#N/A, #DIV/0!) or the spill operator.
			j := i + 1
			for j < len(text) && (craftFormulaWordByte(text[j]) || text[j] == '/' || text[j] == '!') {
				j++
			}
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < len(text) && (text[j] >= '0' && text[j] <= '9' || text[j] == '.') {
				j++
			}
			if j+1 < len(text) && (text[j] == 'E' || text[j] == 'e') {
				k := j + 1
				if text[k] == '+' || text[k] == '-' {
					k++
				}
				if k < len(text) && text[k] >= '0' && text[k] <= '9' {
					for k < len(text) && text[k] >= '0' && text[k] <= '9' {
						k++
					}
					j = k
				}
			}
			i = j
		case craftFormulaWordByte(c) || c == '$':
			j := i
			for j < len(text) && (craftFormulaWordByte(text[j]) || text[j] == '.' || text[j] == '$' || text[j] == '?') {
				j++
			}
			word := text[i:j]
			next := byte(0)
			if j < len(text) {
				next = text[j]
			}
			upper := strings.ToUpper(word)
			switch {
			case next == '(':
				if !craftComputedFunction(word) {
					return false
				}
			case next == '!' || next == '[':
				// A sheet name, or the table of a structured reference.
			case craftFormulaReferenceWord(strings.TrimSuffix(word, ".")):
			case strings.HasPrefix(upper, "_XLPM."):
				// A LET or LAMBDA parameter: bound inside this formula, whose calls are checked.
			case strings.HasPrefix(upper, "_XLETA."):
				// A function passed as a value (GROUPBY(…, _xleta.SUM)).
				if !craftComputedFunction(word[len("_xleta."):]) {
					return false
				}
			default:
				if !namesComputed {
					return false
				}
			}
			previous = word[len(word)-1]
			i = j
			continue
		default:
			if c == '(' && previous == ')' {
				return false // calling the result of an expression, e.g. LAMBDA(x,x)(1)
			}
			i++
		}
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			previous = c
		}
	}
	return true
}

func craftFormulaWordByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '\\' || c >= 0x80
}

// craftFormulaReferenceWord recognizes a cell (A1, $B$2), a column (C, $XFD) or a row ($3)
// of an A1 reference, and the logical constants.
func craftFormulaReferenceWord(word string) bool {
	switch strings.ToUpper(word) {
	case "TRUE", "FALSE":
		return true
	}
	rest := strings.TrimPrefix(word, "$")
	letters := 0
	for letters < len(rest) && (rest[letters] >= 'A' && rest[letters] <= 'Z' || rest[letters] >= 'a' && rest[letters] <= 'z') {
		letters++
	}
	if letters > 3 {
		return false
	}
	digits := strings.TrimPrefix(rest[letters:], "$")
	if letters > 0 && digits == "" {
		return len(rest) == letters // a column, without a trailing $
	}
	if digits == "" {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

// craftWorkbookNamesComputed says whether every defined name of the workbook part passes
// CraftFormulaComputed. An unreadable part counts as untrusted.
func craftWorkbookNamesComputed(part *zip.File) bool {
	if part == nil || part.UncompressedSize64 > 16<<20 {
		return false
	}
	r, err := part.Open()
	if err != nil {
		return false
	}
	defer r.Close()
	d := xml.NewDecoder(io.LimitReader(r, 16<<20))
	var text *strings.Builder
	for {
		token, err := d.Token()
		if err == io.EOF {
			return text == nil
		}
		if err != nil {
			return false
		}
		switch node := token.(type) {
		case xml.StartElement:
			if text != nil {
				return false
			}
			if node.Name == (xml.Name{Space: craftSpreadsheetNS, Local: "definedName"}) {
				text = &strings.Builder{}
			}
		case xml.CharData:
			if text != nil {
				text.Write(node)
			}
		case xml.EndElement:
			if text != nil {
				if !CraftFormulaComputed(strings.TrimPrefix(strings.TrimSpace(text.String()), "="), true) {
					return false
				}
				text = nil
			}
		}
	}
}
