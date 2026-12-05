package texttask

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	ErrInvalidText  = errors.New("invalid text")
	ErrTaskNotFound = errors.New("task not found")
	ErrInvalidState = errors.New("invalid task state")
	ErrNilProcessor = errors.New("processor is required")
	ErrQueueFull    = errors.New("task queue is full")
	ErrStopped      = errors.New("worker pool is stopped")
)

const (
	WorkerCount   = 2
	QueueCapacity = 3
	TaskTimeout   = 5 * time.Second
)

type job struct {
	id   int
	done chan outcome // Only synchronous Process callers need a reply.
}

type outcome struct {
	task Task
	err  error
}

type Service struct {
	mu        sync.RWMutex
	tasks     map[int]Task
	nextID    int
	processor Processor
	queue     chan job
	stopped   bool

	workCtx    context.Context
	cancelWork context.CancelFunc
	workers    sync.WaitGroup
	done       chan struct{}
}

func NewService(processor Processor) (*Service, error) {
	if processor == nil {
		return nil, ErrNilProcessor
	}
	workCtx, cancelWork := context.WithCancel(context.Background())
	service := &Service{
		tasks:      make(map[int]Task),
		nextID:     1,
		processor:  processor,
		queue:      make(chan job, QueueCapacity),
		workCtx:    workCtx,
		cancelWork: cancelWork,
		done:       make(chan struct{}),
	}
	service.workers.Add(WorkerCount)
	for i := 0; i < WorkerCount; i++ {
		go service.worker()
	}
	go func() {
		service.workers.Wait()
		cancelWork()
		close(service.done)
	}()
	return service, nil
}

func validateText(text string) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("%w: text must be valid UTF-8", ErrInvalidText)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: text must contain a non-whitespace character", ErrInvalidText)
	}
	return nil
}

func (service *Service) Create(text string) (Task, error) {
	if err := validateText(text); err != nil {
		return Task{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	task := Task{ID: service.nextID, Text: text, State: Pending}
	service.tasks[task.ID] = task
	service.nextID++
	return task, nil
}

// CreateAndSubmit publishes a new ID only when the queue accepts the job.
func (service *Service) CreateAndSubmit(ctx context.Context, text string) (Task, error) {
	if err := validateText(text); err != nil {
		return Task{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Task{}, err
	}
	task := Task{ID: service.nextID, Text: text, State: Pending}
	queued, err := service.enqueueLocked(task, job{id: task.ID})
	if err != nil {
		return Task{}, err
	}
	service.nextID++
	return queued, nil
}

func (service *Service) Get(id int) (Task, error) {
	service.mu.RLock()
	defer service.mu.RUnlock()
	task, exists := service.tasks[id]
	if !exists {
		return Task{}, fmt.Errorf("%w: id=%d", ErrTaskNotFound, id)
	}
	return task, nil
}

func (service *Service) Process(id int) (Task, error) {
	done := make(chan outcome, 1)
	if err := service.enqueue(job{id: id, done: done}); err != nil {
		return Task{}, err
	}
	result := <-done
	return result.task, result.err
}

func (service *Service) Submit(id int) error {
	return service.enqueue(job{id: id})
}

func (service *Service) enqueue(j job) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.stopped {
		return ErrStopped
	}
	task, exists := service.tasks[j.id]
	if !exists {
		return fmt.Errorf("%w: id=%d", ErrTaskNotFound, j.id)
	}
	_, err := service.enqueueLocked(task, j)
	return err
}

// The same write lock covers channel admission, state publication and queue closure.
func (service *Service) enqueueLocked(task Task, j job) (Task, error) {
	if service.stopped {
		return Task{}, ErrStopped
	}
	if task.State != Pending {
		return Task{}, fmt.Errorf("%w: task %d is %s, expected %s", ErrInvalidState, j.id, task.State, Pending)
	}
	select {
	case service.queue <- j:
		task.State = Queued
		service.tasks[task.ID] = task
		return task, nil
	default:
		return Task{}, ErrQueueFull
	}
}

func (service *Service) worker() {
	defer service.workers.Done()
	for j := range service.queue {
		service.mu.Lock()
		task := service.tasks[j.id]
		task.State = Processing
		service.tasks[j.id] = task
		service.mu.Unlock()

		result, err := service.analyze(task.Text)
		if err != nil {
			task.State = Failed
			task.Error = err.Error()
		} else {
			task.State = Completed
			task.Result = result
		}
		service.mu.Lock()
		service.tasks[j.id] = task
		service.mu.Unlock()
		if j.done != nil {
			j.done <- outcome{task: task, err: err}
		}
	}
}

func (service *Service) analyze(text string) (Result, error) {
	ctx, cancel := context.WithTimeout(service.workCtx, TaskTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	result, err := service.processor.Analyze(ctx, text)
	if err == nil {
		err = ctx.Err()
	}
	return result, err
}

// StopAccepting closes admission immediately. Workers can still drain buffered jobs.
func (service *Service) StopAccepting() {
	service.mu.Lock()
	defer service.mu.Unlock()
	if !service.stopped {
		service.stopped = true
		close(service.queue)
	}
}

func (service *Service) ShutdownContext(ctx context.Context) error {
	service.StopAccepting()
	select {
	case <-service.done:
		return nil
	case <-ctx.Done():
		service.cancelWork()
		return ctx.Err()
	}
}

func (service *Service) Shutdown() {
	_ = service.ShutdownContext(context.Background())
}
