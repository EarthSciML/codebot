package gh

import (
	"context"
	"os"
	"strconv"
	"testing"
)

// TestLiveJobLog: CODEBOT_LIVE=owner/repo CODEBOT_JOB=<job id>.
func TestLiveJobLog(t *testing.T) {
	full, job := os.Getenv("CODEBOT_LIVE"), os.Getenv("CODEBOT_JOB")
	if full == "" || job == "" {
		t.Skip("set CODEBOT_LIVE and CODEBOT_JOB")
	}
	id, _ := strconv.ParseInt(job, 10, 64)
	tok, err := TokenFromGH(context.Background(), envOr("CODEBOT_USER", "ctessum-claude"))
	if err != nil {
		t.Fatal(err)
	}
	owner, name, _ := cut(full)
	log, err := New(tok).JobLog(context.Background(), owner, name, id, 15)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + log)
}
