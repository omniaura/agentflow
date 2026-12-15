package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestPromptCommands(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		in, want string
		fails    bool
	}{
		{[]string{"tokens", "--json"}, "hello world", `"tokens":2`, false},
		{[]string{"tokens", "--max", "1"}, "hello world", "2", true},
		{[]string{"tokens", "--encoding", "nope"}, "hello", "", true},
		{[]string{"inputs", "-"}, ".title Test\n<!user.name>", `{"user":{"name":"example"}}`, false},
		{[]string{"render", "-"}, ".title Test\nHello", "Hello", false},
		{[]string{"render", "-", "--inputs", "-"}, "Hello", "", true},
	} {
		root := &cobra.Command{Use: "af", SilenceUsage: true, SilenceErrors: true}
		addPromptCommands(root)
		root.SetArgs(tc.args)
		root.SetIn(strings.NewReader(tc.in))
		var buf bytes.Buffer
		root.SetOut(&buf)
		err := root.Execute()
		if (err != nil) != tc.fails || !strings.Contains(buf.String(), tc.want) {
			t.Errorf("%v: %q %v", tc.args, buf.String(), err)
		}
	}
}
