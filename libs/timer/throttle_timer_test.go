package timer

import (
	"sync"
	"testing"
	"time"

	// make govet noshadow happy...

	asrt "github.com/stretchr/testify/assert"

	cmtsync "github.com/cometbft/cometbft/libs/sync"
)

type thCounter struct {
	input chan struct{}
	mtx   cmtsync.Mutex
	count int
}

func (c *thCounter) Increment() {
	c.mtx.Lock()
	c.count++
	c.mtx.Unlock()
}

func (c *thCounter) Count() int {
	c.mtx.Lock()
	val := c.count
	c.mtx.Unlock()
	return val
}

// Read should run in a go-routine and
// updates count by one every time a packet comes in
func (c *thCounter) Read() {
	for range c.input {
		c.Increment()
	}
}

func TestThrottle(test *testing.T) {
	assert := asrt.New(test)

	ms := 50
	delay := time.Duration(ms) * time.Millisecond
	longwait := time.Duration(2) * delay
	t := NewThrottleTimer("foo", delay)

	// start at 0
	c := &thCounter{input: t.Ch}
	assert.Equal(0, c.Count())
	go c.Read()

	// waiting does nothing
	time.Sleep(longwait)
	assert.Equal(0, c.Count())

	// send one event adds one
	t.Set()
	time.Sleep(longwait)
	assert.Equal(1, c.Count())

	// send a burst adds one
	for i := 0; i < 5; i++ {
		t.Set()
	}
	time.Sleep(longwait)
	assert.Equal(2, c.Count())

	// send 12, over 2 delay sections, adds 3 or more. It
	// is possible for more to be added if the overhead
	// in executing the loop is large
	short := time.Duration(ms/5) * time.Millisecond
	for i := 0; i < 13; i++ {
		t.Set()
		time.Sleep(short)
	}
	time.Sleep(longwait)
	assert.LessOrEqual(5, c.Count())

	close(t.Ch)
}

// A timer that was never Set must not fire, even when the initial arming in
// NewThrottleTimer elapses before it is stopped.
func TestThrottleTimerNeverSetDoesNotFire(t *testing.T) {
	timers := make([]*ThrottleTimer, 200)
	for i := range timers {
		timers[i] = NewThrottleTimer("never set", time.Nanosecond)
	}
	defer func() {
		for _, tt := range timers {
			tt.Stop()
		}
	}()
	// Ch is unbuffered and fireRoutine sends without blocking, so only a
	// receiver that is already waiting can observe a stale tick.
	done := make(chan struct{})
	fired := make(chan int, len(timers))
	var wg sync.WaitGroup
	for i, tt := range timers {
		wg.Add(1)
		go func(i int, tt *ThrottleTimer) {
			defer wg.Done()
			select {
			case <-tt.Ch:
				fired <- i
			case <-done:
			}
		}(i, tt)
	}
	time.Sleep(50 * time.Millisecond)
	close(done)
	wg.Wait()
	close(fired)
	for i := range fired {
		t.Errorf("timer %d fired without Set", i)
	}
}

// Unset cancels a pending fire, even when the timer already elapsed.
func TestThrottleTimerUnsetCancelsElapsedFire(t *testing.T) {
	for i := 0; i < 50; i++ {
		tt := NewThrottleTimer("unset", time.Nanosecond)
		tt.Set()
		time.Sleep(time.Millisecond) // the timer elapses; nobody receives yet
		tt.Unset()
		select {
		case <-tt.Ch:
			tt.Stop()
			t.Fatalf("iteration %d: timer fired after Unset", i)
		case <-time.After(5 * time.Millisecond):
		}
		tt.Stop()
	}
}
