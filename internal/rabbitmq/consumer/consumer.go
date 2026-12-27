package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"time"

	"github.com/protengplus/proteng-user-mgmt/configs"
	"github.com/protengplus/proteng-user-mgmt/internal/logger"
	"github.com/protengplus/proteng-user-mgmt/repositories"
	"github.com/protengplus/proteng-user-mgmt/utils"

	amqp "github.com/rabbitmq/amqp091-go"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

const (
	consumerTag        = "user-mgmt"
	maxStartupAttempts = 5
	reconnectDelay     = 10 * time.Second
)

var sendRetryDelays = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second}
var errDropMessage = errors.New("message cannot be processed")

type Consumer struct {
	userRepository repositories.UserRepository
	temp           *template.Template
	notify         func(Payload) error
	wait           func(context.Context, time.Duration)
}

type Payload struct {
	UserId    string `json:"user_id"`
	JobId     string `json:"job_id"`
	JobName   string `json:"job_name"`
	JobState  string `json:"job_state"`
	StageId   string `json:"stage_id"`
	StageName string `json:"stage_name"`
}

func NewConsumer(userRepository repositories.UserRepository, temp *template.Template) *Consumer {
	c := &Consumer{
		userRepository: userRepository,
		temp:           temp,
		wait:           waitOrDone,
	}
	c.notify = c.sendJobNotification
	return c
}

// RunConsumer consumes until ctx is cancelled and reconnects whenever the broker goes away
func (c *Consumer) RunConsumer(ctx context.Context, amqpURL string, queueName string) error {
	return c.keepRunning(ctx, func() (bool, error) {
		return c.runSession(ctx, amqpURL, queueName)
	})
}

// keepRunning restarts session until ctx is cancelled
func (c *Consumer) keepRunning(ctx context.Context, session func() (bool, error)) error {
	everConsumed := false
	attempts := 0
	for ctx.Err() == nil {
		attempts++
		consumed, err := session()
		if ctx.Err() != nil {
			break
		}
		if consumed {
			everConsumed = true
			attempts = 0
		}
		logger.Errorf("RabbitMQ consumer stopped (failed attempts in a row: %d): %v", attempts, err)
		if !everConsumed && attempts >= maxStartupAttempts {
			return fmt.Errorf("failed to consume from RabbitMQ after %d attempts: %w", attempts, err)
		}
		c.wait(ctx, reconnectDelay)
	}
	logger.Zap.Info("RabbitMQ consumer shut down")
	return nil
}

// runSession connects, declares the queue and consumes until the connection drops or ctx is cancelled
func (c *Consumer) runSession(ctx context.Context, amqpURL string, queueName string) (bool, error) {
	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		return false, fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return false, fmt.Errorf("open channel: %w", err)
	}
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))

	q, err := ch.QueueDeclare(
		queueName, // name
		true,      // durable
		false,     // delete when unused
		false,     // exclusive
		false,     // no-wait
		nil,       // arguments
	)
	if err != nil {
		return false, fmt.Errorf("declare queue: %w", err)
	}

	if err := ch.Qos(1, 0, false); err != nil {
		return false, fmt.Errorf("set qos: %w", err)
	}

	msgs, err := ch.Consume(
		q.Name,
		consumerTag,
		false,
		false,
		false,
		false,
		nil,
	)
	if err != nil {
		return false, fmt.Errorf("register consumer: %w", err)
	}

	logger.Infof(" [*] Waiting for messages from %s", q.Name)
	c.consume(ctx, msgs)
	select {
	case amqpErr := <-closed:
		if amqpErr != nil {
			return true, amqpErr
		}
	default:
	}
	return true, errors.New("delivery channel closed")
}

// consume handles one message at a time until msgs closes or ctx is cancelled
func (c *Consumer) consume(ctx context.Context, msgs <-chan amqp.Delivery) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-msgs:
			if !ok {
				return
			}
			logger.Infof("Received a job notification (%d bytes)", len(d.Body))
			c.handle(ctx, d)
		}
	}
}

// handle acks only after the email is sent, so a crash in between can send it twice but never lose it
func (c *Consumer) handle(ctx context.Context, d amqp.Delivery) {
	err := c.process(ctx, d.Body)
	switch {
	case err == nil:
		err = d.Ack(false)
	case ctx.Err() != nil && !errors.Is(err, errDropMessage):
		logger.Warnf("Shutting down before the job notification was sent, requeuing: %v", err)
		err = d.Nack(false, true)
	default:
		logger.Errorf("Dropping job notification: %v", err)
		err = d.Nack(false, false)
	}
	if err != nil {
		logger.Errorf("Failed to settle job notification: %v", err)
	}
}

// process retries temporary failures such as an SMTP or database outage
func (c *Consumer) process(ctx context.Context, body []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: panic: %v", errDropMessage, r)
		}
	}()

	var payload Payload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("%w: unmarshal payload: %v", errDropMessage, err)
	}

	for _, delay := range sendRetryDelays {
		err = c.notify(payload)
		if err == nil || errors.Is(err, errDropMessage) {
			return err
		}
		logger.Warnf("Failed to send job notification, retrying in %s: %v", delay, err)
		c.wait(ctx, delay)
		if ctx.Err() != nil {
			return err
		}
	}
	return c.notify(payload)
}

func (c *Consumer) sendJobNotification(payload Payload) error {
	if !primitive.IsValidObjectID(payload.UserId) {
		return fmt.Errorf("%w: invalid user id", errDropMessage)
	}
	user, err := c.userRepository.FindById(payload.UserId)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return fmt.Errorf("%w: user not found", errDropMessage)
	}
	if err != nil {
		return fmt.Errorf("find user: %w", err)
	}

	emailData := utils.EmailData{
		URL:       jobDetailURL(payload.JobId),
		FirstName: user.Name,
		Subject:   jobNotificationSubject(payload.JobName, payload.JobState),
		JobName:   payload.JobName,
		JobState:  payload.JobState,
		StageID:   payload.StageId,
		StageName: payload.StageName,
	}
	if err := utils.SendEmail(user, &emailData, c.temp, "jobStatusNotification"); err != nil {
		return fmt.Errorf("send email: %w", err)
	}
	return nil
}

func waitOrDone(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// older conductor messages have no job_id, so fall back to the dashboard
func jobDetailURL(jobID string) string {
	if jobID == "" {
		return configs.Config.Origin + "/dashboard"
	}
	return configs.Config.Origin + "/dashboard/job-detail/" + jobID
}

func jobNotificationSubject(jobName string, jobState string) string {
	switch jobState {
	case "COMPLETED":
		return fmt.Sprintf("Your job \"%s\" has completed", jobName)
	case "FAILED":
		return fmt.Sprintf("Your job \"%s\" has failed", jobName)
	default:
		return fmt.Sprintf("Update on your job \"%s\"", jobName)
	}
}
