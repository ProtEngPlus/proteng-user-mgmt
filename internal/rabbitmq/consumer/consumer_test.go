package consumer

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/protengplus/proteng-user-mgmt/configs"
	"github.com/protengplus/proteng-user-mgmt/internal/logger"
	"github.com/protengplus/proteng-user-mgmt/models"
	"github.com/protengplus/proteng-user-mgmt/repositories"

	amqp "github.com/rabbitmq/amqp091-go"
	"go.mongodb.org/mongo-driver/mongo"
	"go.uber.org/zap"
)

func TestMain(m *testing.M) {
	logger.Zap = zap.NewNop()
	os.Exit(m.Run())
}

var errTemporary = errors.New("temporary failure")

func noWait(context.Context, time.Duration) {}

func TestKeepRunning(t *testing.T) {
	t.Run("gives up when the first connection never works", func(t *testing.T) {
		calls := 0
		c := &Consumer{wait: noWait}
		err := c.keepRunning(context.Background(), func() (bool, error) {
			calls++
			return false, errTemporary
		})
		if !errors.Is(err, errTemporary) {
			t.Errorf("err = %v, want it to wrap %v", err, errTemporary)
		}
		if calls != maxStartupAttempts {
			t.Errorf("calls = %d, want %d", calls, maxStartupAttempts)
		}
	})

	t.Run("reconnects through a long outage once it has consumed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		const outage = maxStartupAttempts * 3
		calls := 0
		c := &Consumer{wait: noWait}
		err := c.keepRunning(ctx, func() (bool, error) {
			calls++
			switch {
			case calls == 1:
				return true, errTemporary
			case calls <= 1+outage:
				return false, errTemporary
			default:
				cancel()
				return true, nil
			}
		})
		if err != nil {
			t.Errorf("err = %v, want nil", err)
		}
		if calls != outage+2 {
			t.Errorf("calls = %d, want %d", calls, outage+2)
		}
	})

	t.Run("stops during the reconnect pause", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		c := &Consumer{wait: func(context.Context, time.Duration) { cancel() }}
		err := c.keepRunning(ctx, func() (bool, error) {
			calls++
			return true, errTemporary
		})
		if err != nil || calls != 1 {
			t.Errorf("err = %v, calls = %d, want nil and 1", err, calls)
		}
	})
}

func TestConsume(t *testing.T) {
	t.Run("returns when the delivery channel closes", func(t *testing.T) {
		msgs := make(chan amqp.Delivery)
		close(msgs)
		(&Consumer{}).consume(context.Background(), msgs)
	})

	t.Run("does not take a message after cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		msgs := make(chan amqp.Delivery, 1)
		msgs <- amqp.Delivery{}
		(&Consumer{}).consume(ctx, msgs)
		if len(msgs) != 1 {
			t.Error("message was taken after cancel")
		}
	})

	t.Run("keeps going after a malformed message", func(t *testing.T) {
		ack := &fakeAcknowledger{}
		msgs := make(chan amqp.Delivery, 2)
		msgs <- amqp.Delivery{Acknowledger: ack, Body: []byte("not json")}
		msgs <- amqp.Delivery{Acknowledger: ack, Body: []byte(`{}`)}
		close(msgs)
		c := &Consumer{wait: noWait, notify: func(Payload) error { return nil }}
		c.consume(context.Background(), msgs)
		if want := []string{"drop", "ack"}; !reflect.DeepEqual(ack.events, want) {
			t.Errorf("events = %v, want %v", ack.events, want)
		}
	})
}

type fakeAcknowledger struct{ events []string }

func (f *fakeAcknowledger) Ack(uint64, bool) error {
	f.events = append(f.events, "ack")
	return nil
}

func (f *fakeAcknowledger) Nack(_ uint64, _ bool, requeue bool) error {
	event := "drop"
	if requeue {
		event = "requeue"
	}
	f.events = append(f.events, event)
	return nil
}

func (f *fakeAcknowledger) Reject(uint64, bool) error {
	f.events = append(f.events, "reject")
	return nil
}

func TestHandle(t *testing.T) {
	maxTries := len(sendRetryDelays) + 1
	tests := []struct {
		name           string
		notify         func(try int) error
		cancelOnWait   bool
		wantTries      int
		wantSettlement string
	}{
		{"acks a sent email", func(int) error { return nil }, false, 1, "ack"},
		{"retries a temporary failure", func(try int) error {
			if try < 3 {
				return errTemporary
			}
			return nil
		}, false, 3, "ack"},
		{"drops after the last try", func(int) error { return errTemporary }, false, maxTries, "drop"},
		{"does not retry a hopeless message", func(int) error { return errDropMessage }, false, 1, "drop"},
		{"drops on panic", func(int) error { panic("boom") }, false, 1, "drop"},
		{"requeues on shutdown", func(int) error { return errTemporary }, true, 1, "requeue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tries := 0
			ack := &fakeAcknowledger{}
			c := &Consumer{
				notify: func(Payload) error {
					tries++
					return tt.notify(tries)
				},
				wait: func(context.Context, time.Duration) {
					if tt.cancelOnWait {
						cancel()
					}
				},
			}
			c.handle(ctx, amqp.Delivery{Acknowledger: ack, Body: []byte(`{}`)})
			if tries != tt.wantTries {
				t.Errorf("tries = %d, want %d", tries, tt.wantTries)
			}
			if want := []string{tt.wantSettlement}; !reflect.DeepEqual(ack.events, want) {
				t.Errorf("events = %v, want %v", ack.events, want)
			}
		})
	}
}

type fakeUserRepository struct {
	repositories.UserRepository
	err error
}

func (f fakeUserRepository) FindById(string) (*models.User, error) { return nil, f.err }

func TestSendJobNotificationUserLookup(t *testing.T) {
	const validID = "64b7f0c2a1b2c3d4e5f60718"
	tests := []struct {
		name     string
		userID   string
		err      error
		wantDrop bool
	}{
		{"invalid id", "nope", nil, true},
		{"unknown user", validID, mongo.ErrNoDocuments, true},
		{"database down", validID, errTemporary, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewConsumer(fakeUserRepository{err: tt.err}, nil)
			err := c.sendJobNotification(Payload{UserId: tt.userID})
			if err == nil || errors.Is(err, errDropMessage) != tt.wantDrop {
				t.Errorf("err = %v, want drop = %v", err, tt.wantDrop)
			}
		})
	}
}

func TestWaitOrDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	waitOrDone(ctx, time.Minute)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("waited %s after cancel", elapsed)
	}
	waitOrDone(context.Background(), time.Millisecond)
}

func TestJobDetailURL(t *testing.T) {
	configs.Config.Origin = "http://localhost:5173"

	if got, want := jobDetailURL("abc123"), "http://localhost:5173/dashboard/job-detail/abc123"; got != want {
		t.Errorf("jobDetailURL(id) = %q, want %q", got, want)
	}
	if got, want := jobDetailURL(""), "http://localhost:5173/dashboard"; got != want {
		t.Errorf("jobDetailURL(\"\") = %q, want %q", got, want)
	}
}

func TestJobNotificationSubject(t *testing.T) {
	tests := []struct {
		state string
		want  string
	}{
		{"COMPLETED", `Your job "my job" has completed`},
		{"FAILED", `Your job "my job" has failed`},
		{"ONGOING", `Update on your job "my job"`},
	}
	for _, tt := range tests {
		if got := jobNotificationSubject("my job", tt.state); got != tt.want {
			t.Errorf("jobNotificationSubject(%q) = %q, want %q", tt.state, got, tt.want)
		}
	}
}
