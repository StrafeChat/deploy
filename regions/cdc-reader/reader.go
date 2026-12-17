package main

import (
	"context"
	"errors"
	cdc "github.com/scylladb/scylla-cdc-go"
	"log"
)

func launchReader(ctx context.Context, config *cdc.ReaderConfig, f *factory) (context.CancelFunc, chan error, error) {
	reader, err := cdc.NewReader(ctx, config)
	if err != nil {
		return nil, nil, err
	}
	child, stopCause := context.WithCancelCause(ctx)
	stop := func() { stopCause(context.Canceled) }
	f.abort = func(err error) { log.Printf("fencing fixture reader: %v", err); stopCause(err) }
	done := make(chan error, 1)
	go func() {
		runErr := reader.Run(child)
		if cause := context.Cause(child); cause != nil && !errors.Is(cause, context.Canceled) {
			runErr = cause
		}
		done <- runErr
	}()
	return stop, done, nil
}
