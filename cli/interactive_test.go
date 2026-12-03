package cli

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/therealshek/enma-harness/tools"
)

func TestApprovalInputDoesNotExecuteRejectedCommand(t *testing.T) {
	root := t.TempDir()
	for _, input := range []string{"r\n", "\n", "invalid\n", "", "f\nInspect the diff first.\n"} {
		s := newToolSession(root, bufio.NewScanner(strings.NewReader(input)))

		output := tools.ExecuteWithContext(context.Background(), s, "run_command", `{"command":"touch marker"}`)
		if !strings.Contains(output, "denied") {
			t.Fatalf("rejected command ran: %q", output)
		}

		if strings.HasPrefix(input, "f") && !strings.Contains(output, "Inspect the diff first.") {
			t.Fatalf("feedback missing from result: %q", output)
		}

		if _, err := os.Stat(filepath.Join(root, "marker")); !os.IsNotExist(err) {
			t.Fatalf("rejected command created marker: %v", err)
		}
	}

	s := newToolSession(root, bufio.NewScanner(strings.NewReader("a\n")))
	if !s.Prompt(tools.PermissionRequest{Tool: "run_command", Scope: "go test"}).Approved {
		t.Fatal("approve input was rejected")
	}
}
