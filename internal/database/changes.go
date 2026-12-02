package database

import (
	"context"
	"sync"

	"github.com/govengers/livewire"
)

// ChangeFeed is livewire's change feed in process (plan D4): writes publish the tables they
// changed, the monitor publishes the virtual table pool, and every running engine hears them. serve
// is one process per state directory, so nothing is missed between processes.
type ChangeFeed struct {
	mutex       sync.Mutex
	subscribers map[int]func(livewire.Change)
	next        int
}

// NewChangeFeed returns a feed nobody listens to yet.
func NewChangeFeed() *ChangeFeed {
	return &ChangeFeed{subscribers: map[int]func(livewire.Change){}}
}

// Run delivers every change published while ctx lives; it resyncs once at the start, as a feed does
// after every connect.
func (f *ChangeFeed) Run(ctx context.Context, onChange func(livewire.Change), onResync func()) error {
	f.mutex.Lock()
	id := f.next
	f.next++
	f.subscribers[id] = onChange
	f.mutex.Unlock()
	defer func() {
		f.mutex.Lock()
		delete(f.subscribers, id)
		f.mutex.Unlock()
	}()
	onResync()
	<-ctx.Done()
	return ctx.Err()
}

// Publish reports a change of every table named. The ID is unknown here and not needed: vibemon's
// reads are objects and lists, which re-run on any change of their tables.
func (f *ChangeFeed) Publish(tables ...string) {
	if len(tables) == 0 {
		return
	}
	f.mutex.Lock()
	subscribers := make([]func(livewire.Change), 0, len(f.subscribers))
	for _, subscriber := range f.subscribers {
		subscribers = append(subscribers, subscriber)
	}
	f.mutex.Unlock()
	for _, table := range tables {
		for _, subscriber := range subscribers {
			subscriber(livewire.Change{Table: table, Operation: livewire.ChangeUpdate})
		}
	}
}
