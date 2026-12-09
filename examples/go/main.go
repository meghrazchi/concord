// Command main sends a transactional email with the Concord Go SDK.
//
//	CONCORD_API_KEY=concord_test_... FROM=hi@acme.com TO=delivered@sandbox.concord.dev go run ./examples/go
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/meghrazchi/concord/pkg/concord"
)

func main() {
	if err := run(); err != nil {
		slog.New(slog.NewTextHandler(os.Stderr, nil)).Error("example failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	opts := []concord.Option{}
	if u := os.Getenv("CONCORD_API_URL"); u != "" {
		opts = append(opts, concord.WithBaseURL(u))
	}
	client, err := concord.New(os.Getenv("CONCORD_API_KEY"), opts...)
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	res, err := client.Send(ctx, &concord.SendRequest{
		From:    os.Getenv("FROM"),
		To:      []string{os.Getenv("TO")},
		Subject: "Hello from Concord",
		Text:    "It works.",
		Tags:    []string{"example"},
	})
	switch {
	case errors.Is(err, concord.ErrSuppressed):
		return fmt.Errorf("recipient is suppressed: %w", err)
	case errors.Is(err, concord.ErrDomainNotVerified):
		return fmt.Errorf("verify the sending domain first: %w", err)
	case err != nil:
		return fmt.Errorf("send: %w", err)
	}
	fmt.Println("queued", res.MessageID, "accepted", res.Accepted)

	for ev, err := range client.Events(ctx, res.MessageID, &concord.ListOptions{Limit: 20}) {
		if err != nil {
			return fmt.Errorf("list events: %w", err)
		}
		fmt.Println(ev.OccurredAt.Format(time.RFC3339), ev.Type, ev.Recipient)
	}
	return nil
}
