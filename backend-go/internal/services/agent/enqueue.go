package agent

import (
	"context"
	"database/sql"

	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

// linkImageJob makes the Agent image row and its queued job commit or roll back together.
// The hook uses the enqueue connection so both stores participate in one SQLite transaction.
func (r *RunContext) linkImageJob(rowID string) ijstore.EnqueueImageJobOption {
	return ijstore.WithEnqueueTransactionHook(func(ctx context.Context, conn *sql.Conn, job *ijstore.JobRecord) error {
		if err := r.store.SetImageJobOnConn(ctx, conn, rowID, job.JobID, r.ownerForWrite()); err != nil {
			r.handleStoreErr(err)
			return err
		}
		return nil
	})
}
