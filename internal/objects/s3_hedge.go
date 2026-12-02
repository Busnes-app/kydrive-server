package objects

import (
	"context"
	"io"
	"log"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// ponytail: one spare PUT across all buckets and orgs in this process, with no wait queue.
var putHedgeSlot = make(chan struct{}, 1)

var putHedgeStarted, putHedgeWon, putPrimaryWon, putHedgeRejected atomic.Uint64

func logPutHedge(event string, counter *atomic.Uint64, size int64) {
	log.Printf("S3 PUT hedge: event=%s total=%d sealed_bytes=%d", event, counter.Add(1), size)
}

func (w *s3Draft) putSingle(key string, size int64) error {
	put := func(ctx context.Context) error {
		_, err := w.st.b.c.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(w.st.b.bucket), Key: aws.String(key),
			Body: io.NewSectionReader(w.File, 0, size), ContentLength: aws.Int64(size),
		})
		return err
	}
	if w.st.hedgeDelay <= 0 {
		return put(w.ctx)
	}

	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	type result struct {
		err   error
		hedge bool
	}
	results := make(chan result, 2)
	var primaryDone atomic.Bool
	timer := time.NewTimer(w.st.hedgeDelay)
	defer timer.Stop()
	go func() {
		err := put(ctx)
		primaryDone.Store(true)
		results <- result{err: err}
	}()
	select {
	case r := <-results:
		return r.err
	case <-ctx.Done():
		return (<-results).err
	case <-timer.C:
	}

	select {
	case putHedgeSlot <- struct{}{}:
	default:
		if !primaryDone.Load() && ctx.Err() == nil {
			logPutHedge("cap_rejected", &putHedgeRejected, size)
		}
		return (<-results).err
	}

	started := false
	go func() {
		// The timer may have fired just as the primary finished or the caller cancelled.
		err := context.Canceled
		if ctx.Err() == nil && !primaryDone.Load() {
			started = true
			err = put(ctx)
		}
		<-putHedgeSlot
		results <- result{err: err, hedge: true}
	}()
	first := <-results
	if first.err == nil {
		cancel()
	}
	// Neither SDK call may still be using the spool when Publish discards it.
	second := <-results
	if first.err != nil && (second.err == nil || first.hedge) {
		first = second
	}
	if started {
		logPutHedge("started", &putHedgeStarted, size)
		if first.err == nil {
			if first.hedge {
				logPutHedge("hedge_won", &putHedgeWon, size)
			} else {
				logPutHedge("primary_won", &putPrimaryWon, size)
			}
		}
	}
	return first.err
}
