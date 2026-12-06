package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/eval"
	"github.com/therealshek/enma-harness/harness"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

// RunEvalCommand parses flags and executes `enma eval` or `-diff`, returning a process exit code.
func RunEvalCommand(args []string) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	runnerName := fs.String("harness", "enma", "agent to evaluate (enma or opencode)")
	suite := fs.String("suite", "", "eval suite name under "+config.DefaultEvalsDir)
	tasksDir := fs.String("tasks", "", "path to eval tasks directory")
	resultsDir := fs.String("results", "", "path to eval results directory")
	runs := fs.Int("runs", config.DefaultEvalRuns, "number of trials per task")
	filter := fs.String("filter", "", "substring filter for task names")
	model := fs.String("model", config.DefaultModel, "model name override")
	apiURL := fs.String("url", config.ChatCompletionsURL, "chat completions endpoint URL")
	diffArg := fs.String("diff", "", "compare two run IDs or directories as runA,runB")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	resolvedSuite, resolvedTasks, resolvedResults, err := resolveEvalPaths(
		config.DefaultEvalsDir, *suite, *tasksDir, *resultsDir, *diffArg != "",
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, styleError("Eval usage:"), err)

		return 2
	}

	if *diffArg != "" {
		return runEvalDiff(*diffArg, resolvedResults)
	}

	ctx := context.Background()

	var openCode *eval.OpenCodeRunner

	switch *runnerName {
	case "enma":
	case "opencode":
		openCode, err = eval.NewOpenCodeRunner(ctx, *model, *apiURL)
		if err != nil {
			fmt.Fprintln(os.Stderr, styleError("OpenCode setup:"), err)

			return 1
		}
	default:
		fmt.Fprintln(os.Stderr, styleError("Eval usage:"), "harness must be enma or opencode")

		return 2
	}

	summary, err := eval.Run(ctx, eval.Config{
		OpenCode:   openCode,
		Suite:      resolvedSuite,
		TasksDir:   resolvedTasks,
		ResultsDir: resolvedResults,
		Filter:     *filter,
		Model:      *model,
		Runs:       *runs,
		RunTrial: func(ctx context.Context, workDir string, task eval.Task, store *threads.Store) (string, error) {
			toolSession := &tools.Session{
				ProjectRoot:   workDir,
				DisableGrants: true,
				Prompt:        eval.PromptFuncForTask(task, workDir),
			}

			runner := harness.NewRunner(store, workDir, toolSession)
			runner.Model = *model
			runner.APIURL = *apiURL
			runner.MaxTurns = task.MaxTurns
			runner.PendingThreadName = task.Name

			runErr := runner.RunPrompt(ctx, task.Prompt, harness.TurnHooks{})

			threadID := ""
			if runner.ActiveThread != nil {
				threadID = runner.ActiveThread.ID
			}

			return threadID, runErr
		},
		OnProgress: func(taskName string, trial, total int, passed bool, durationMS int64) {
			status := styleError("FAIL")
			if passed {
				status = styleSuccess("PASS")
			}

			fmt.Printf("[%s] %s (%d/%d) %dms\n", status, taskName, trial, total, durationMS)
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, styleError("Eval failed:"), err)

		return 1
	}

	fmt.Println()
	fmt.Print(eval.FormatTable(summary))
	fmt.Printf("Saved to %s\n", filepath.Join(resolvedResults, summary.RunID))

	return 0
}

func resolveEvalPaths(evalsDir, suite, tasksDir, resultsDir string, isDiff bool) (string, string, string, error) {
	suite = strings.TrimSpace(suite)
	tasksDir = strings.TrimSpace(tasksDir)
	resultsDir = strings.TrimSpace(resultsDir)

	if suite != "" {
		if tasksDir != "" || resultsDir != "" {
			return "", "", "", fmt.Errorf("cannot combine -suite with -tasks or -results")
		}

		if err := validateSuiteName(suite); err != nil {
			return "", "", "", err
		}

		suiteDir := filepath.Join(evalsDir, suite)

		return suite, filepath.Join(suiteDir, "tasks"), filepath.Join(suiteDir, "results"), nil
	}

	if isDiff {
		if tasksDir != "" {
			return "", "", "", fmt.Errorf("-tasks cannot be used with -diff")
		}

		return "", "", resultsDir, nil
	}

	if tasksDir == "" {
		return "", "", "", missingSuiteError(evalsDir)
	}

	cleanTasks := filepath.Clean(tasksDir)
	parent := filepath.Dir(cleanTasks)

	if resultsDir == "" {
		if filepath.Base(cleanTasks) == "tasks" && parent != "." && parent != string(filepath.Separator) {
			resultsDir = filepath.Join(parent, "results")
		} else {
			return "", "", "", fmt.Errorf("-results is required when -tasks does not end in /tasks")
		}
	}

	inferredSuite := ""
	if filepath.Base(cleanTasks) == "tasks" && filepath.Clean(filepath.Dir(parent)) == filepath.Clean(evalsDir) {
		inferredSuite = filepath.Base(parent)
	}

	return inferredSuite, cleanTasks, filepath.Clean(resultsDir), nil
}

func validateSuiteName(suite string) error {
	if suite == "." || suite == ".." || filepath.IsAbs(suite) || strings.ContainsAny(suite, `/\`) {
		return fmt.Errorf("invalid suite name %q: expected a single directory name", suite)
	}

	return nil
}

func missingSuiteError(evalsDir string) error {
	suites := discoverSuites(evalsDir)
	if len(suites) == 0 {
		return fmt.Errorf("pass -suite <name> or -tasks <dir> -results <dir>")
	}

	return fmt.Errorf("pass -suite <name> (available: %s) or -tasks <dir>", strings.Join(suites, ", "))
}

func discoverSuites(evalsDir string) []string {
	entries, err := os.ReadDir(evalsDir)
	if err != nil {
		return nil
	}

	var suites []string

	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}

		if info, err := os.Stat(filepath.Join(evalsDir, e.Name(), "tasks")); err == nil && info.IsDir() {
			suites = append(suites, e.Name())
		}
	}

	slices.Sort(suites)

	return suites
}

func runEvalDiff(spec, resultsDir string) int {
	aSpec, bSpec, ok := strings.Cut(spec, ",")
	if !ok || strings.TrimSpace(aSpec) == "" || strings.TrimSpace(bSpec) == "" {
		fmt.Fprintln(os.Stderr, styleError("Usage: enma eval [-suite <name> | -results <dir>] -diff <runA>,<runB>"))

		return 2
	}

	resolveRun := func(s string) (string, error) {
		s = strings.TrimSpace(s)
		if info, err := os.Stat(s); err == nil && info.IsDir() {
			return s, nil
		}

		if resultsDir == "" {
			return "", fmt.Errorf("pass -suite <name> or -results <dir> to compare run ID %q", s)
		}

		return filepath.Join(resultsDir, s), nil
	}

	pathA, err := resolveRun(aSpec)
	if err != nil {
		fmt.Fprintln(os.Stderr, styleError("Eval usage:"), err)

		return 2
	}

	pathB, err := resolveRun(bSpec)
	if err != nil {
		fmt.Fprintln(os.Stderr, styleError("Eval usage:"), err)

		return 2
	}

	a, err := eval.LoadOrBuildSummary(pathA)
	if err != nil {
		fmt.Fprintln(os.Stderr, styleError("Error loading run A:"), err)

		return 1
	}

	b, err := eval.LoadOrBuildSummary(pathB)
	if err != nil {
		fmt.Fprintln(os.Stderr, styleError("Error loading run B:"), err)

		return 1
	}

	fmt.Print(eval.FormatDiff(a, b))

	return 0
}
