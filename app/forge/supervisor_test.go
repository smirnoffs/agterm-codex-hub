package forge

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/umputun/agterm-hub/app/forge/mocks"
	"github.com/umputun/agterm-hub/app/forge/program"
)

func TestCodexSupervisor(t *testing.T) {
	for _, tc := range []struct {
		answer string
		valid  bool
	}{
		{`{"Task":4,"Reason":"continue"}`, true}, {`{"Task":0,"Reason":"new"}`, true}, {`{"Task":5,"Reason":"unknown"}`, false}, {`{"Reason":"missing"}`, false},
	} {
		runner := &mocks.RunnerMock{RunFunc: func(_ context.Context, c program.Command) ([]byte, error) {
			require.Equal(t, "'/bin/codex'", c.Model.Line)
			require.Contains(t, c.Args, "read-only")
			require.Contains(t, c.Args, "--ephemeral")
			require.Contains(t, c.Args, "--ignore-user-config")
			require.Contains(t, string(c.Input), "untrusted")
			return fmt.Appendf(nil, `{"type":"item.completed","item":{"type":"agent_message","text":%q}}`, tc.answer), nil
		}}
		tasks := []Candidate{{ID: 4, Title: "untrusted"}}
		_, err := Recommend(t.Context(), runner, "/bin/codex", "continue", tasks)
		require.Equal(t, tc.valid, err == nil)
		_, err = Assess(t.Context(), runner, "/bin/codex", tasks[0])
		require.Equal(t, tc.valid && tc.answer == `{"Task":4,"Reason":"continue"}`, err == nil)
	}
}
