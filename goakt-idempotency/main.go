// MIT License
//
// Copyright (c) 2022-2026 GoAkt Team
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

// Command goakt-idempotency shows what a sender learns when an actor crashes
// after an external write succeeds but before it replies.
//
// Supervision restores the actor system to a stable state: here the restart
// directive brings the worker back at the same address. It does not replay the
// message that was being processed and does not tell the sender how that
// message ended. The sender of an Ask gets a request timeout; the sender of a
// Tell learns nothing. Either way the outcome is unknown, so the sender
// resolves it by the operation's idempotency key instead of replaying the
// write.
package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tochemey/goakt/v4/actor"
	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/log"
	"github.com/tochemey/goakt/v4/supervisor"
)

// Debit asks the worker to take Amount from the account. Key identifies the
// operation, not the attempt: every retry of the same debit reuses it.
type Debit struct {
	Key    string
	Amount int
}

// Debited is the worker's reply to a Debit.
type Debited struct {
	Key     string
	Balance int
}

// Lookup asks the worker whether the operation identified by Key was applied.
type Lookup struct {
	Key string
}

// LookupResult answers a Lookup. Applied is false when the ledger has no
// record of the key.
type LookupResult struct {
	Key     string
	Applied bool
	Balance int
}

// Ledger stands in for an external system such as a database. It lives
// outside the actor, so it survives the actor's restart. It records each
// idempotency key in the same critical section as the write, which is what a
// database transaction would do.
type Ledger struct {
	mu      sync.Mutex
	balance int
	// results holds the balance recorded for each applied key, so a retry of
	// an applied operation returns the original result instead of writing
	// again.
	results map[string]int
	// writes counts the debits actually applied, to show that nothing was
	// written twice.
	writes int
	// crashAfterWrite makes the next worker turn panic after its write
	// commits. It is a fault injection switch and is cleared once used.
	crashAfterWrite bool
}

// NewLedger creates a ledger holding the given opening balance.
func NewLedger(balance int) *Ledger {
	return &Ledger{balance: balance, results: make(map[string]int)}
}

// Apply debits amount once per key and reports whether this call wrote. A key
// that was already applied returns its recorded balance without writing.
func (x *Ledger) Apply(key string, amount int) (int, bool) {
	x.mu.Lock()

	balance, applied := x.results[key]
	if !applied {
		x.balance -= amount
		x.results[key] = x.balance
		x.writes++
		balance = x.balance
	}

	x.mu.Unlock()
	return balance, !applied
}

// Lookup returns the balance recorded for key and whether key was applied.
func (x *Ledger) Lookup(key string) (int, bool) {
	x.mu.Lock()
	balance, ok := x.results[key]
	x.mu.Unlock()
	return balance, ok
}

// Writes returns the number of debits applied so far.
func (x *Ledger) Writes() int {
	x.mu.Lock()
	writes := x.writes
	x.mu.Unlock()
	return writes
}

// Balance returns the current balance.
func (x *Ledger) Balance() int {
	x.mu.Lock()
	balance := x.balance
	x.mu.Unlock()
	return balance
}

// CrashAfterNextWrite arms the fault injection switch for the next debit.
func (x *Ledger) CrashAfterNextWrite() {
	x.mu.Lock()
	x.crashAfterWrite = true
	x.mu.Unlock()
}

// Worker applies debits to the ledger and answers lookups.
type Worker struct {
	ledger *Ledger
}

var _ actor.Actor = (*Worker)(nil)

// PreStart logs every start, so the restart is visible in the output.
func (x *Worker) PreStart(ctx *actor.Context) error {
	ctx.ActorSystem().Logger().Infof("  PreStart  %s", ctx.ActorName())
	return nil
}

// PostStop logs every stop.
func (x *Worker) PostStop(ctx *actor.Context) error {
	ctx.ActorSystem().Logger().Infof("  PostStop  %s", ctx.ActorName())
	return nil
}

// Receive applies debits and answers lookups. When the fault injection switch
// is armed, it panics after the write commits and before the reply.
func (x *Worker) Receive(ctx *actor.ReceiveContext) {
	switch msg := ctx.Message().(type) {
	case *actor.PostStart:
	case *Debit:
		balance, wrote := x.ledger.Apply(msg.Key, msg.Amount)
		if wrote {
			ctx.Logger().Infof("  %s: debit committed, balance=%d", msg.Key, balance)
		} else {
			ctx.Logger().Infof("  %s: already applied, no write, balance=%d", msg.Key, balance)
		}

		if x.ledger.takeCrash() {
			ctx.Logger().Warnf("  %s: worker crashes before replying", msg.Key)
			panic("worker crashed after the write")
		}

		ctx.Response(&Debited{Key: msg.Key, Balance: balance})
	case *Lookup:
		balance, applied := x.ledger.Lookup(msg.Key)
		ctx.Response(&LookupResult{Key: msg.Key, Applied: applied, Balance: balance})
	default:
		ctx.Unhandled()
	}
}

// main runs the Ask scenario, then the Tell scenario, then a keyed retry, and
// prints the ledger to show that each operation was written once.
func main() {
	ctx := context.Background()
	logger := log.DefaultLogger

	system, err := actor.NewActorSystem("Idempotency", actor.WithLogger(logger))
	if err != nil {
		logger.Fatal(err)
	}

	if err := system.Start(ctx); err != nil {
		logger.Fatal(err)
	}

	ledger := NewLedger(1000)
	restart := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective))

	worker, err := system.Spawn(ctx, "worker", &Worker{ledger: ledger}, actor.WithSupervisor(restart))
	if err != nil {
		logger.Fatal(err)
	}

	logger.Info("--- Ask: the worker crashes after the write, before the reply ---")
	ledger.CrashAfterNextWrite()

	_, err = actor.Ask(ctx, worker, &Debit{Key: "op-1", Amount: 100}, time.Second)
	if errors.Is(err, gerrors.ErrRequestTimeout) {
		logger.Info("caller: request timed out, the outcome of op-1 is unknown")
	}

	if err := resolve(ctx, logger, worker, "op-1"); err != nil {
		logger.Fatal(err)
	}

	logger.Info("--- Tell: the same crash, the sender learns nothing ---")
	ledger.CrashAfterNextWrite()

	if err := actor.Tell(ctx, worker, &Debit{Key: "op-2", Amount: 50}); err == nil {
		logger.Info("sender: Tell returned once the message was enqueued, nothing more")
	}

	if err := resolve(ctx, logger, worker, "op-2"); err != nil {
		logger.Fatal(err)
	}

	logger.Info("--- retrying op-1 with the same key returns the recorded result ---")

	reply, err := actor.Ask(ctx, worker, &Debit{Key: "op-1", Amount: 100}, time.Second)
	if err != nil {
		logger.Fatal(err)
	}

	logger.Infof("caller: op-1 balance=%d", reply.(*Debited).Balance)
	logger.Infof("ledger: balance=%d after %d writes for two operations", ledger.Balance(), ledger.Writes())

	if err := system.Stop(ctx); err != nil {
		logger.Fatal(err)
	}
}

// resolve asks the worker, by key, whether the operation was applied. The
// lookup is served by the restarted worker at the same address. A running worker at the same address
// says nothing about the previous operation; only the lookup does.
func resolve(ctx context.Context, logger log.Logger, worker *actor.PID, key string) error {
	reply, err := actor.Ask(ctx, worker, &Lookup{Key: key}, time.Second)
	if err != nil {
		return err
	}

	result := reply.(*LookupResult)
	logger.Infof("worker running again at %s", worker.Path())
	logger.Infof("caller: lookup %s applied=%v balance=%d, no replay needed", key, result.Applied, result.Balance)
	return nil
}

// takeCrash reports whether the fault injection switch is armed and disarms
// it.
func (x *Ledger) takeCrash() bool {
	x.mu.Lock()
	crash := x.crashAfterWrite
	x.crashAfterWrite = false
	x.mu.Unlock()
	return crash
}
