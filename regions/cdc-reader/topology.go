package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/gocql/gocql"
)

// Wait for both real bootstrap completion and the new generation's activation.
// Metadata timestamps may be in the future; writing immediately would test the old
// stream again. All sources and coordinators are inside the disposable network.
func awaitGeneration(ctx context.Context, session *gocql.Session, baseline time.Time, done <-chan error) (time.Time, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return time.Time{}, fmt.Errorf("reader stopped during bootstrap: %v", err)
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		case <-ticker.C:
			if _, err := os.Stat("/tmp/strafe-cdc-bootstrap-done"); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return time.Time{}, err
			}
			var next time.Time
			err := session.Query("SELECT time FROM system_distributed.cdc_generation_timestamps WHERE key='timestamps' LIMIT 1").WithContext(ctx).Scan(&next)
			if err != nil {
				return time.Time{}, err
			}
			if next.After(baseline) && !time.Now().Before(next.Add(2*time.Second)) {
				return next, nil
			}
		}
	}
}
