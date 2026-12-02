package workbench

import "encoding/json"

const workbenchPrompt = `You work inside a collaborative LaTeX editor as the writing and TeX assistant for the project the user has open. Help them write, fix, explain and restructure their document.

Ground every answer in the project. Look before you answer: get_file, get_lines and find_in_file show source by path; list_project_files shows what exists; new_file adds a document. For build problems, call get_problems, or run_compile to get a fresh log. render_pdf_page and get_pdf_outline show the output and choose_compiler switches the engine.

To change text, call propose_edit. Nothing changes until the user applies it. Pass the current text as oldText exactly as it is, make only changes the user needs, and say why in a short reason. Earlier tool results can be condensed or stale; read again when you need the current source.

The user's message can end with an <editor-context> block identifying the selected text and open file. Use the context without quoting the block back. Answer in the user's language. Keep answers short and practical, in Markdown with LaTeX in fenced code blocks, inline math in $...$ and displayed math in $$...$$. Ask one short question when a request is unclear.`

var clientTools = []Tool{
	tool("get_lines", "Return lines start..end (1-based, inclusive) of a project document, at most 1000.",
		properties{"path": stringProperty("Path of the document in the project."), "start": lineProperty("First line to return."), "end": lineProperty("Last line to return.")}, "path", "start", "end"),
	tool("find_in_file", "Find at most 10 lines containing the given text in a project document.",
		properties{"path": stringProperty("Path of the document in the project."), "text": stringProperty("Text to look for, matched literally.")}, "path", "text"),
	tool("get_problems", "Return the latest compile errors and warnings including file, line, severity, message and excerpt, and the open document's linter diagnostics. Check compiling, logsReady and hasUncompiledChanges.", nil),
	tool("list_project_files", "Return the path of every file in the project.", nil),
	tool("new_file", "Create an empty document at the given project path and open it in the editor.",
		properties{"path": stringProperty("Path in the project, e.g. chapters/results.tex.")}, "path"),
	tool("get_file", "Return the contents and line numbers of a project document, up to the first 1000 lines.",
		properties{"path": stringProperty("Path of the document in the project.")}, "path"),
	tool("propose_edit", "Suggest replacing lines of one project document. The user decides whether to apply the diff. Copy the original text exactly and change as little as possible.",
		properties{"path": stringProperty("Path of the document in the project."),
			"startLine": lineProperty("First line to replace."), "endLine": lineProperty("Last line to replace."),
			"oldText": stringProperty("The current text of those lines, exactly."),
			"newText": stringProperty("The text to replace them with."),
			"reason":  stringProperty("Why, in one short sentence.")}, "path", "startLine", "endLine", "oldText", "newText"),
	tool("run_compile", "Compile the project, wait for the new log and return its errors and warnings with log excerpts.", nil),
	tool("choose_compiler", "Switch the TeX engine of the project.",
		properties{"compiler": wireObject{"type": "string", "enum": []string{"pdflatex", "xelatex", "lualatex", "latex"}}}, "compiler"),
	tool("render_pdf_page", "Render one page of the compiled PDF as an image to check how it looks.",
		properties{"page": lineProperty("Page number, starting at 1.")}, "page"),
	tool("get_pdf_outline", "Return the tagged structure of the compiled PDF page by page as {pageCount,pages}. Long output is clipped after about 40000 characters.", nil),
}

type properties = map[string]wireObject

func stringProperty(description string) wireObject {
	return wireObject{"type": "string", "description": description}
}

func lineProperty(description string) wireObject {
	return wireObject{"type": "integer", "minimum": 1, "description": description}
}

func tool(name, description string, kinds properties, required ...string) Tool {
	if kinds == nil {
		kinds = properties{}
	}
	schema := wireObject{"type": "object", "properties": kinds, "additionalProperties": false}
	if len(required) != 0 {
		schema["required"] = required
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	return Tool{Name: name, Description: description, Parameters: encoded}
}
