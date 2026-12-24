//go:build integration

package rules_test

import (
	"path/filepath"
	"testing"

	"github.com/CyanAutomation/merm8/internal/parser"
	"github.com/CyanAutomation/merm8/internal/rules"
)

func TestNoDisconnectedNodes_BareStandaloneNodeFromRealParser(t *testing.T) {
	parserInstance, err := parser.New(filepath.Join("..", "..", "parser-node", "parse.ts"))
	if err != nil {
		t.Fatalf("create real parser: %v", err)
	}
	defer parserInstance.Close()

	diagram, syntaxError, err := parserInstance.Parse("flowchart TD\n  orphan\n")
	if err != nil {
		t.Fatalf("parse standalone-node flowchart: %v", err)
	}
	if syntaxError != nil {
		t.Fatalf("unexpected Mermaid syntax error: %#v", syntaxError)
	}

	issues := (rules.NoDisconnectedNodes{}).Run(diagram, nil)
	if len(issues) != 1 || issues[0].Message != "node is disconnected: orphan" {
		t.Fatalf("expected a disconnected-node issue for orphan, got %#v", issues)
	}
}
