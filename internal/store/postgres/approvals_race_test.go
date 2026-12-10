package postgres

import (
	"context"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// TestRequestApprovalForAnswersARowDecidedMidRequest: a re-request finds the live row by conflict, and a decision committing before its read-back must not turn the row it found into no row. A statement-level trigger lands that decision in the window deterministically: it fires even when DO NOTHING inserts nothing.
func TestRequestApprovalForAnswersARowDecidedMidRequest(t *testing.T) {
	t.Parallel()

	rawURL := newDatabase(t)
	ctx := context.Background()
	st := openStore(t, rawURL, "app")

	err := st.StartRun(ctx, store.NewRun{ID: "r1", JobName: "deploy", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatal(err)
	}

	first, err := st.RequestApprovalFor(ctx, "r1", "gate", "deploy", "ship it?")
	if err != nil {
		t.Fatal(err)
	}

	_, err = rawDB(t, rawURL).ExecContext(ctx, `
		CREATE FUNCTION steps.decide_mid_request() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			UPDATE steps.approvals SET status = 'rejected' WHERE status = 'pending';
			RETURN NULL;
		END $$;
		CREATE TRIGGER decide_mid_request AFTER INSERT ON steps.approvals
			FOR EACH STATEMENT EXECUTE FUNCTION steps.decide_mid_request();
	`)
	if err != nil {
		t.Fatal(err)
	}

	again, err := st.RequestApprovalFor(ctx, "r1", "gate", "deploy", "ship it?")
	if err != nil || again != first {
		t.Fatalf("RequestApprovalFor after a decision landed mid-request = %d, %v; want the row it found, %d", again, err, first)
	}
}
