package tools

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/therealshek/enma-harness/config"
	"mvdan.cc/sh/v3/syntax"
)

// analyzeCommand classifies the complete Bash tree before considering session grants.
func analyzeCommand(command, root, dir string, tainted bool) PermissionRequest {
	req := PermissionRequest{Tool: "run_command", Action: "run command", Target: command,
		Directory: dir, Decision: Allow, Reason: "literal inspection command"}

	tree, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(tree.Stmts) == 0 {
		req.Decision = Deny
		req.Reason = "invalid or empty Bash command"

		return req
	}

	// Complex syntax can execute more than the visible outer command and is never remembered.
	simple := len(tree.Stmts) == 1
	deniedRedirect := false

	var calls [][]string

	syntax.Walk(tree, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			if n.Negated || n.Background || n.Coprocess || n.Disown || len(n.Redirs) != 0 {
				simple = false
			}
		case *syntax.CallExpr:
			args, literal := literalArgs(n.Args)
			if !literal || len(n.Assigns) != 0 || len(args) == 0 {
				simple = false
			}

			if literal && len(args) != 0 {
				calls = append(calls, args)
			}
		case *syntax.Redirect:
			simple = false

			if words, ok := literalArgs([]*syntax.Word{n.Word}); ok {
				deniedRedirect = deniedRedirect || deniedCommand(append([]string{"redirect"}, words...), root, dir) != ""
			}
		case *syntax.File, *syntax.Word, *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted:
		default:
			if node != nil {
				simple = false
			}
		}

		return true
	})

	if deniedRedirect {
		req.Decision = Deny
		req.Reason = "redirection to a secret or harness state path is disabled"

		return req
	}

	// Denials in nested commands take precedence over approval of an outer expression.
	for _, args := range calls {
		if reason := deniedCommand(args, root, dir); reason != "" {
			req.Decision = Deny
			req.Reason = reason

			return req
		}
	}

	if !simple || len(calls) != 1 {
		req.Decision = Ask
		req.Reason = "compound commands, expansions, assignments or redirects need fresh approval"

		return req
	}

	args := calls[0]

	name := filepath.Base(args[0])
	if slices.Contains(config.RunDestructiveCommands, name) || destructiveGit(args) {
		req.Decision = Ask
		req.Reason = "destructive command; session approvals never apply"

		if name == "rm" {
			for _, arg := range args[1:] {
				if arg == "--recursive" || arg == "--force" || (strings.HasPrefix(arg, "-") && strings.ContainsAny(arg, "rRf")) {
					req.Reason = "recursive or forceful deletion; fresh approval required"
				}
			}
		}

		return req
	}

	inspection := args[0] == name && safeReadCommand(args)

	if tainted {
		req.Decision = Ask
		req.Reason = "session has read untrusted data; fresh approval required"

		if inspection {
			req.CleanDecision = Allow
		}

		return req
	}

	if inspection {
		return req
	}

	req.Decision = Ask
	req.Reason = "command is not covered by an automatic allow rule"

	for _, family := range config.RunSessionFamilies {
		if len(args) >= 2 && args[0]+" "+args[1] == family && safeSessionFamily(args[2:]) {
			req.Scope = family + " with the same flags and working directory; package targets may vary"

			flags := make([]string, 0, len(args))
			for _, arg := range args[2:] {
				if strings.HasPrefix(arg, "-") {
					flags = append(flags, arg)
				}
			}

			req.grantKey = root + "\x00" + dir + "\x00" + family + "\x00" + strings.Join(flags, "\x00")

			break
		}
	}

	return req
}

// ParseSimpleCommandArgs extracts literal argv from a single simple Bash command.
func ParseSimpleCommandArgs(command string) ([]string, bool) {
	args, err := ParseSimpleCommand(command)

	return args, err == nil
}

// ParseSimpleCommand returns literal argv or describes the syntax preventing a match.
func ParseSimpleCommand(command string) ([]string, error) {
	tree, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(tree.Stmts) == 0 {
		return nil, errors.New("submit a valid, non-empty Bash command")
	}

	stmt := tree.Stmts[0]
	switch {
	case stmt.Negated:
		return nil, errors.New(`remove shell negation "!"`)
	case stmt.Background:
		return nil, errors.New(`remove background operator "&"`)
	case stmt.Coprocess || stmt.Disown:
		return nil, errors.New("remove the coprocess or disown operator")
	case len(tree.Stmts) > 1:
		return nil, errors.New(`remove the extra statement separated by ";" or a newline`)
	case len(stmt.Redirs) > 0:
		redir := stmt.Redirs[0]
		if redir.N != nil && redir.N.Value == "2" && redir.Op == syntax.DplOut && redir.Word.Lit() == "1" {
			return nil, errors.New(`remove redirect "2>&1" because run_command already combines stdout and stderr`)
		}

		return nil, fmt.Errorf("remove redirect operator %q", redir.Op.String())
	}

	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		if left, ok := cmd.X.Cmd.(*syntax.CallExpr); ok && len(left.Args) > 0 && left.Args[0].Lit() == "cd" && cmd.Op == syntax.AndStmt {
			return nil, errors.New(`remove the "cd ... &&" prefix and use cwd if a different working directory is needed`)
		}

		return nil, fmt.Errorf("remove compound command operator %q", cmd.Op.String())
	case *syntax.CallExpr:
		if len(cmd.Assigns) != 0 {
			return nil, errors.New("remove shell assignments")
		}

		args, ok := literalArgs(cmd.Args)
		if !ok {
			return nil, errors.New("use literal arguments without shell expansions, unquoted globs, or escapes")
		}

		if len(args) > 0 {
			return args, nil
		}
	}

	return nil, errors.New("submit a single command without shell groups or control flow")
}

// literalArgs accepts quoted text but leaves expansion and escaped syntax unclassified.
func literalArgs(words []*syntax.Word) ([]string, bool) {
	args := make([]string, 0, len(words))
	for _, word := range words {
		arg, ok := literalParts(word.Parts, false)
		if !ok {
			return nil, false
		}

		args = append(args, arg)
	}

	return args, true
}

func literalParts(parts []syntax.WordPart, quoted bool) (string, bool) {
	var out strings.Builder

	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.Contains(p.Value, "\\") || (!quoted && strings.ContainsAny(p.Value, "*?[]{}~")) {
				return "", false
			}

			out.WriteString(p.Value)
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}

			out.WriteString(p.Value)
		case *syntax.DblQuoted:
			value, ok := literalParts(p.Parts, true)
			if !ok || p.Dollar {
				return "", false
			}

			out.WriteString(value)
		default:
			return "", false
		}
	}

	return out.String(), true
}

// deniedCommand identifies mandatory restrictions using executable, options and resolved targets.
func deniedCommand(args []string, root, dir string) string {
	name := filepath.Base(args[0])
	if slices.Contains(config.RunDeniedCommands, name) {
		return "privileged or host administration commands are disabled"
	}

	for _, arg := range args[1:] {
		if _, value, ok := strings.Cut(arg, "="); ok {
			arg = value
		}

		target := arg
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}

		// Paths printed inside the sandbox use a stable mount location.
		if !isOutsideProjectRoot(config.RunSandboxRoot, target) {
			rel, _ := filepath.Rel(config.RunSandboxRoot, target)
			target = filepath.Join(root, rel)
		}

		real, err := resolveRealPath(target)
		if err != nil {
			return "cannot resolve command target"
		}

		if matchesSensitivePath(root, real, config.SecretPaths) || isHarnessStatePath(real) {
			return "secret and harness state paths are unavailable to commands"
		}

		if name == "rm" || name == "rmdir" {
			if real == root || !isOutsideProjectRoot(real, root) {
				return "deletion of the project root or an ancestor is disabled"
			}
		}
	}

	return ""
}

func destructiveGit(args []string) bool {
	if filepath.Base(args[0]) != "git" || len(args) < 2 {
		return false
	}

	return slices.Contains([]string{"reset", "clean", "restore", "checkout", "rebase"}, args[1])
}

// safeReadCommand excludes options that run programs or write output files.
func safeReadCommand(args []string) bool {
	flags, ok := config.RunReadFlags[args[0]]
	if !ok {
		return false
	}

	if args[0] == "uniq" {
		return uniqReadsOnly(args[1:], flags)
	}

	if args[0] == "rg" {
		return rgReadsOnly(args[1:], flags)
	}

	for _, arg := range args[1:] {
		if strings.HasPrefix(arg, "-") && !slices.Contains(flags, arg) {
			return false
		}
	}

	// Bash printf can assign variables and evaluate array subscripts. Only text formats allow.
	if args[0] == "printf" && len(args) > 1 {
		format := args[1]
		if format == "--" && len(args) > 2 {
			format = args[2]
		}

		if strings.Contains(format, "%") && !slices.Contains(config.RunPrintfFormats, format) {
			return false
		}
	}

	return true
}

// rgReadsOnly permits allowlisted rg flags plus literal -g/--glob pattern values.
func rgReadsOnly(args, flags []string) bool {
	optionsEnded := false

	for i := 0; i < len(args); i++ {
		arg := args[i]

		if !optionsEnded && arg == "--" {
			optionsEnded = true

			continue
		}

		if optionsEnded || !strings.HasPrefix(arg, "-") {
			continue
		}

		if glob, ok := strings.CutPrefix(arg, "--glob="); ok {
			if glob == "" || strings.HasPrefix(glob, "-") {
				return false
			}

			continue
		}

		if arg == "-g" || arg == "--glob" {
			if i+1 >= len(args) {
				return false
			}

			glob := args[i+1]
			if glob == "" || strings.HasPrefix(glob, "-") {
				return false
			}

			i++

			continue
		}

		if glob, ok := strings.CutPrefix(arg, "-g"); ok {
			if glob == "" || strings.HasPrefix(glob, "-") {
				return false
			}

			continue
		}

		if !slices.Contains(flags, arg) {
			return false
		}
	}

	return true
}

// uniqReadsOnly treats a second operand as an output file that requires approval.
func uniqReadsOnly(args, flags []string) bool {
	operands := 0
	optionsEnded := false

	for _, arg := range args {
		if !optionsEnded && arg == "--" {
			optionsEnded = true

			continue
		}

		if !optionsEnded && arg != "-" && strings.HasPrefix(arg, "-") {
			if !slices.Contains(flags, arg) {
				return false
			}

			continue
		}

		operands++
		if operands > 1 {
			return false
		}
	}

	return true
}

// safeSessionFamily permits targets and self-contained flags, never interpreter or wrapper options.
func safeSessionFamily(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			if !slices.Contains(config.RunSessionFlags, arg) {
				return false
			}
		} else if strings.HasPrefix(arg, "/") || strings.HasPrefix(arg, "..") || strings.Contains(arg, "=") {
			return false
		}
	}

	return true
}

// commandDirectory confines the command working directory to a resolved project directory.
func commandDirectory(root, dir string) (string, string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", fmt.Errorf("resolve project root: %w", err)
	}

	realRoot, err = filepath.Abs(realRoot)
	if err != nil {
		return "", "", err
	}

	if dir == "" {
		dir = "."
	}

	if !filepath.IsAbs(dir) {
		dir = filepath.Join(realRoot, dir)
	}

	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", fmt.Errorf("resolve working directory: %w", err)
	}

	if isOutsideProjectRoot(realRoot, realDir) {
		return "", "", fmt.Errorf("working directory must be inside the project")
	}

	if isUntrustedPath(realRoot, realDir) {
		return "", "", fmt.Errorf("working directory is unavailable: %s", config.RunUntrustedNotice)
	}

	return realRoot, realDir, nil
}
