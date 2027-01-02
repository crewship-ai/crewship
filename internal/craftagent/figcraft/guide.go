package figcraft

// guide is what each tool is for, in the words an agent searches with
// (craft_tools ranks by the words of a tool's name and description). The
// engine's own label and parameters follow it.
var guide = map[string]string{
	"node.find": "Find layers, buttons, labels, texts by their text (text: \"Odeslat\") or name: returns ids and, for each, layers: name, type, text and the instance (in_instance) or main component (in_main_component) it belongs to. " +
		"\"The button X\" (tlačítko X) is the instance whose text is X: find it by text, then change that instance (its id) or its layers, not the main component. Najdi tlačítko, text, vrstvu.",
	"node.get":             "Read one layer by id: type, fill colour, text, size, position, children, overrides.",
	"component.list":       "List the main components (Button …) and how many instances each has.",
	"component.properties": "Read the text and variant properties of a component or of one instance (id), with the instance's values.",
	"node.set": "Change a layer's colour (fill, barva: modrá #2563EB), stroke, size, position, name, opacity or visibility by ids. " +
		"On an instance (a button, tlačítko) or a layer inside it this is an override of that instance only. " +
		"A main component, or a layer inside it, changes every instance and is refused unless the person asked for all of them (mainComponent: true). Změň barvu tlačítka.",
	"text.set": "Change the text of a text layer by id (uprav text, přepiš text tlačítka; the text of a button, tlačítko). On the text layer of an instance (find it with node.find by text; in_instance) this is an override of that button only; " +
		"the main component's text layer changes every instance and is refused unless the person asked for all of them (mainComponent: true).",
	"instance.setProperties": "Set an instance's component properties (its text property such as Label, a variant) by ids: changes that button's text through its property, the component stays as it is.",
	"command.batch":          "Omit onError or set it to abort. Use a new request_id if parameters change. Batch write tools atomically, e.g. button (tlačítko) colour (node.set) and text (text.set).",
	"node.create":            "Create a layer (rectangle, text, frame …) in a parent frame.",
	"layout.add":             "Add auto layout to frames by ids.",
	"edit.delete":            "Delete layers by ids.",
}

func describe(id, label, params string) string {
	desc := label
	if params != "" {
		desc += ". Parameters: " + params
	}
	if g := guide[id]; g != "" {
		desc = g + " " + desc
	}
	return desc
}
