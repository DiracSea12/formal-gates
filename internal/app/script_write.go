package app

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const scriptPathExpression = `('[^'\r\n]*'|"[^"\r\n]*"|[[:alpha:]_][[:alnum:]_]*)`

var (
	pythonExecutable = regexp.MustCompile(`^python(?:[0-9]+(?:\.[0-9]+)*)?$`)
	scriptAssignment = regexp.MustCompile(`\b([[:alpha:]_][[:alnum:]_]*)\s*=\s*(?:(?:pathlib\.)?Path\s*\(\s*)?` + scriptPathExpression + `\s*\)?\s*(?:[;\r\n]|$)`)
	pythonPathWrite  = regexp.MustCompile(`(?:\b(?:(?:pathlib\.)?Path\s*\(\s*` + scriptPathExpression + `\s*\)|([[:alpha:]_][[:alnum:]_]*))\s*)?\.\s*(write_text|write_bytes|touch|unlink|rmdir|rename|replace)\s*\(`)
	pythonOpen       = regexp.MustCompile(`(?:\b(?:io\.)?open|(?:\b(?:(?:pathlib\.)?Path\s*\(\s*` + scriptPathExpression + `\s*\)|([[:alpha:]_][[:alnum:]_]*))\s*)?(\.)\s*open)\s*\(`)
	pythonFileChange = regexp.MustCompile(`\b(os\.(?:remove|unlink|rmdir|removedirs|rename|replace)|shutil\.(?:rmtree|move|copy|copy2|copyfile))\s*\(`)
	scriptPathValue  = regexp.MustCompile(`^` + scriptPathExpression + `$`)
	nodeFileWrite    = regexp.MustCompile(`\b(writeFile|appendFile|createWriteStream|truncate|unlink|rm|rmdir|rename|copyFile|cp|open)(?:Sync)?\s*\(\s*(?:` + scriptPathExpression + `\s*([,)])(?:\s*` + scriptPathExpression + `\s*[,\)])?)?`)
	powershellAssign = regexp.MustCompile(`(?i)\$([[:alpha:]_][[:alnum:]_]*)\s*=\s*('[^'\r\n]*'|"[^"\r\n]*")`)
	powershellFile   = regexp.MustCompile(`(?i)\[(?:System\.)?IO\.File\]::(?:WriteAllText|WriteAllBytes|WriteAllLines|AppendAllText|AppendAllLines|Create|Delete)\s*\(\s*('[^'\r\n]*'|"[^"\r\n]*"|\$\{env:[^}]+\}|\$(?:env:)?[[:alpha:]_][[:alnum:]_]*)?`)
)

// Common script file APIs share the shell write wall's target and role checks.
func scriptWriteTargets(command string, tokens []string, cwd string) (targets []statedWrite) {
	if len(tokens) == 0 {
		return nil
	}
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(tokens[0])), ".exe")
	python := name == "py" || pythonExecutable.MatchString(name)
	node := name == "node" || name == "nodejs"
	powershell := name == "powershell" || name == "pwsh"
	if !python && !node && !powershell {
		return powershellWriteTargets(command)
	}
	var source string
	for index, token := range tokens[1:] {
		if (python && token == "-c" || node && (token == "-e" || token == "--eval") || powershell && (strings.EqualFold(token, "-Command") || strings.EqualFold(token, "-c"))) && index+2 < len(tokens) {
			source = tokens[index+2]
			if powershell {
				source = strings.Join(tokens[index+2:], " ")
			}
			break
		}
	}
	if source == "" && strings.Contains(command, "<<") {
		_, source, _ = strings.Cut(command, "\n")
		if end := strings.LastIndexByte(source, '\n'); end >= 0 {
			source = source[:end]
		}
	}
	if source == "" && cwd != "" {
		for index := 1; index < len(tokens); index++ {
			token := tokens[index]
			if token == "-m" || token == "-" {
				break
			}
			if token == "-X" || token == "-W" || node && (token == "-r" || token == "--require") {
				index++
				continue
			}
			if strings.HasPrefix(token, "-") {
				continue
			}
			path, known := resolveWritePath(token, cwd)
			if known {
				if body, err := os.ReadFile(path); err == nil {
					source = string(body)
				}
			}
			break
		}
	}
	if powershell {
		paths, vcsPaths := bashWriteTargets(source, cwd)
		for _, path := range append(paths, vcsPaths...) {
			// Resolved targets are literal paths, including any dollar signs.
			targets = append(targets, statedWrite{path: "'" + path + "'"})
		}
		return targets
	}
	bindings := map[string]string{}
	for _, match := range scriptAssignment.FindAllStringSubmatch(source, -1) {
		bindings[match[1]] = match[2]
	}
	value := func(expression string) string {
		for range len(bindings) + 1 {
			if len(expression) >= 2 && (expression[0] == '\'' || expression[0] == '"') && scriptPathValue.MatchString(expression) {
				return expression[1 : len(expression)-1]
			}
			expression = bindings[expression]
		}
		return ""
	}
	appendTarget := func(expression string, sources ...string) {
		for index, source := range sources {
			sources[index] = value(source)
		}
		targets = append(targets, statedWrite{path: value(expression), sources: sources})
	}
	if node {
		for _, match := range nodeFileWrite.FindAllStringSubmatch(source, -1) {
			if match[1] == "open" && (match[4] == "'r'" || match[4] == `"r"`) {
				continue
			}
			if match[1] != "copyFile" && match[1] != "cp" {
				appendTarget(match[2])
			}
			switch match[1] {
			case "rename", "copyFile":
				appendTarget(match[4])
			case "cp":
				// An existing directory receives the contents of the source, which the script does not name.
				appendTarget(match[4], "")
			}
		}
		return targets
	}
	for _, location := range pythonPathWrite.FindAllStringIndex(source, -1) {
		match := pythonPathWrite.FindStringSubmatch(source[location[0]:location[1]])
		// os mutations use their source and destination arguments below.
		if match[2] == "os" {
			continue
		}
		arguments := pythonCallArguments(source[location[1]:])
		// str.replace takes old and new; Path.replace takes only a target.
		if match[3] == "replace" && len(arguments) > 1 && arguments[1] != "" {
			continue
		}
		path := match[1]
		if path == "" {
			path = match[2]
		}
		appendTarget(path)
		if match[3] == "rename" || match[3] == "replace" {
			appendTarget(arguments[0])
		}
	}
	for _, location := range pythonFileChange.FindAllStringIndex(source, -1) {
		match := pythonFileChange.FindStringSubmatch(source[location[0]:location[1]])
		arguments := pythonCallArguments(source[location[1]:])
		if !strings.HasPrefix(match[1], "shutil.copy") {
			appendTarget(arguments[0])
		}
		switch match[1] {
		case "os.rename", "os.replace", "shutil.move", "shutil.copy", "shutil.copy2", "shutil.copyfile":
			destination := ""
			if len(arguments) > 1 {
				destination = arguments[1]
			}
			appendTarget(destination, arguments[0])
		}
	}

	for _, location := range pythonOpen.FindAllStringIndex(source, -1) {
		match := pythonOpen.FindStringSubmatch(source[location[0]:location[1]])
		path := match[1]
		if path == "" {
			path = match[2]
		}
		method := match[3] != ""
		mode := "'r'"
		positional := 0
		for _, argument := range pythonCallArguments(source[location[1]:]) {
			if argument == "" {
				continue
			}
			key, value, keyword := strings.Cut(argument, "=")
			keyword = keyword && !strings.ContainsAny(key, "'\"")
			if keyword {
				switch strings.TrimSpace(key) {
				case "file":
					if !method {
						path = strings.TrimSpace(value)
					}
				case "mode":
					mode = strings.TrimSpace(value)
				}
			} else {
				if !method && positional == 0 {
					path = argument
				} else if method && positional == 0 || !method && positional == 1 {
					mode = argument
				}
				positional++
			}
		}
		if len(mode) >= 2 && (mode[0] == '\'' || mode[0] == '"') && strings.ContainsAny(mode[1:len(mode)-1], "wax+") {
			appendTarget(path)
		}
	}

	return targets
}

func powershellWriteTargets(source string) (targets []statedWrite) {
	for _, match := range powershellFile.FindAllStringSubmatch(source, -1) {
		targets = append(targets, statedWrite{path: match[1]})
	}
	for _, segment := range commandSegments(source) {
		tokens := splitCommandTokens(segment, true)
		if len(tokens) == 0 {
			continue
		}
		name := strings.ToLower(tokens[0])
		switch name {
		case "set-content", "add-content", "out-file", "new-item", "remove-item", "clear-content", "copy-item", "move-item", "rename-item":
		default:
			continue
		}
		var paths, names, destinations []string
		directory := false
		for index := 1; index < len(tokens); index++ {
			token := tokens[index]
			if strings.HasPrefix(token, "-") {
				switch strings.ToLower(token) {
				case "-path", "-literalpath", "-filepath":
					if index+1 < len(tokens) {
						index++
						paths = append(paths, tokens[index])
					}
				case "-destination", "-newname":
					if index+1 < len(tokens) {
						index++
						destinations = append(destinations, tokens[index])
					}
				case "-name":
					if index+1 < len(tokens) {
						index++
						names = append(names, tokens[index])
					}
				case "-itemtype", "-type":
					if index+1 < len(tokens) {
						index++
						directory = strings.EqualFold(strings.Trim(tokens[index], `"'`), "directory")
					}
				case "-force", "-append", "-recurse", "-nonewline":
				default:
					index++
				}
			} else if len(paths) == 0 {
				paths = append(paths, token)
			} else if len(destinations) == 0 && (name == "copy-item" || name == "move-item" || name == "rename-item") {
				destinations = append(destinations, token)
			}
		}
		if directory {
			continue
		}
		if name != "copy-item" {
			for _, path := range paths {
				targets = append(targets, statedWrite{path: path, sources: names})
			}
		}
		for _, destination := range destinations {
			targets = append(targets, statedWrite{path: destination, sources: paths})
		}
	}
	return targets
}

// heredocEnd keeps stdin source in its invoking command segment.
func heredocEnd(command string, start int) int {
	header, body, found := strings.Cut(command[start+2:], "\n")
	if !found {
		return start
	}
	words := strings.Fields(strings.TrimLeft(header, "- \t"))
	if len(words) == 0 {
		return start
	}
	delimiter := strings.Trim(words[0], `"'`)
	offset := len(command) - len(body)
	for _, line := range strings.SplitAfter(body, "\n") {
		offset += len(line)
		if strings.TrimSpace(line) == delimiter {
			return offset - len(line) + len(strings.TrimRight(line, "\r\n"))
		}
	}
	return len(command)
}

// pythonCallArguments splits the call at unquoted, top-level commas.
func pythonCallArguments(source string) []string {
	var arguments []string
	start, depth := 0, 0
	var quote byte
	for index := 0; index < len(source); index++ {
		char := source[index]
		if quote != 0 {
			if char == '\\' {
				index++
			} else if char == quote {
				quote = 0
			}
			continue
		}
		switch char {
		case '\'', '"':
			quote = char
		case '(', '[', '{':
			depth++
		case ')':
			if depth == 0 {
				return append(arguments, strings.TrimSpace(source[start:index]))
			}
			depth--
		case ']', '}':
			depth--
		case ',':
			if depth == 0 {
				arguments = append(arguments, strings.TrimSpace(source[start:index]))
				start = index + 1
			}
		}
	}
	return append(arguments, strings.TrimSpace(source[start:]))
}
