package texttask

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type waitingProcessor struct{}

func (waitingProcessor) Analyze(ctx context.Context, text string) (Result, error) {
	if text == "slow" {
		<-ctx.Done()
		return Result{}, ctx.Err()
	}
	return (TextAnalyzer{}).Analyze(ctx, text)
}

func TestProcessingDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(waitingProcessor{})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Shutdown()
		slow := createTask(t, service, "slow")
		start := time.Now()
		task, err := service.Process(slow.ID)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != TaskTimeout {
			t.Fatalf("Process returned %v after %v", err, time.Since(start))
		}
		stored, err := service.Get(slow.ID)
		if err != nil || stored != task || task.State != Failed || task.Error != context.DeadlineExceeded.Error() || task.Result != (Result{}) {
			t.Fatalf("unexpected timed-out task: %+v (%v)", stored, err)
		}
		next := createTask(t, service, "ok")
		completed, err := service.Process(next.ID)
		if err != nil || completed.State != Completed {
			t.Fatalf("task after timeout: %+v, %v", completed, err)
		}
	})
}

func TestShutdownDeadlineCancelsRunningAndQueuedJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(waitingProcessor{})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Shutdown()
		var ids []int
		for range WorkerCount + 1 {
			task, err := service.CreateAndSubmit(t.Context(), "slow")
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, task.ID)
			synctest.Wait()
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := service.ShutdownContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ShutdownContext returned %v", err)
		}
		service.Shutdown() // Join after forced cancellation.
		for _, id := range ids {
			task, err := service.Get(id)
			if err != nil || task.State != Failed || task.Error != context.Canceled.Error() || task.Result != (Result{}) {
				t.Fatalf("task %d after forced shutdown: %+v (%v)", id, task, err)
			}
		}
	})
}

func TestAnalyzerHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := (TextAnalyzer{}).Analyze(ctx, "Hello Go world")
	if !errors.Is(err, context.Canceled) || result != (Result{}) {
		t.Fatalf("canceled analysis = %+v, %v", result, err)
	}
}
