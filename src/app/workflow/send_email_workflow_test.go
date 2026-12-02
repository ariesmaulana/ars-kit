package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ariesmaulana/ars-kit/src/app/notification/email"
	"github.com/ariesmaulana/ars-kit/src/app/notification/email/emailfakes"
	"github.com/ariesmaulana/ars-kit/src/app/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSendEmailWorkflow(t *testing.T) {
	ctx := context.Background()

	rows := []struct {
		name          string
		msg           email.EmailMessage
		sendErr       error
		retryCount    int
		wantTextCalls int
		wantHTMLCalls int
		wantStatus    workflow.Status
		wantTextAfter string
		wantHTMLAfter string
	}{
		{
			name: "text-only message uses SendText and redacts Text on completion",
			msg: email.EmailMessage{
				To:      []string{"alice@example.com"},
				Subject: "Reset",
				Text:    "secret reset token",
			},
			wantTextCalls: 1,
			wantHTMLCalls: 0,
			wantStatus:    workflow.StatusDone,
			wantTextAfter: "[redacted]",
			wantHTMLAfter: "",
		},
		{
			name: "HTML message uses SendHTML and redacts both Text and HTML on completion",
			msg: email.EmailMessage{
				To:      []string{"bob@example.com"},
				Subject: "Verify",
				Text:    "plain secret",
				HTML:    "<p>html secret</p>",
			},
			wantTextCalls: 0,
			wantHTMLCalls: 1,
			wantStatus:    workflow.StatusDone,
			wantTextAfter: "[redacted]",
			wantHTMLAfter: "[redacted]",
		},
		{
			name: "permanent send failure exhausts retries and redacts payload",
			msg: email.EmailMessage{
				To:      []string{"carol@example.com"},
				Subject: "Fail",
				Text:    "plain secret",
				HTML:    "<p>html secret</p>",
			},
			sendErr:       errors.New("smtp unavailable"),
			retryCount:    3,
			wantTextCalls: 0,
			wantHTMLCalls: 1,
			wantStatus:    workflow.StatusFailed,
			wantTextAfter: "[redacted]",
			wantHTMLAfter: "[redacted]",
		},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			fs := newFakeStore()
			senderFake := &emailfakes.SenderFake{}
			senderFake.SendTextStub = func(_ context.Context, msg email.EmailMessage) error {
				assert.Equal(t, r.msg.To, msg.To)
				assert.Equal(t, r.msg.Subject, msg.Subject)
				assert.Equal(t, r.msg.Text, msg.Text)
				return r.sendErr
			}
			senderFake.SendHTMLStub = func(_ context.Context, msg email.EmailMessage) error {
				assert.Equal(t, r.msg.To, msg.To)
				assert.Equal(t, r.msg.Subject, msg.Subject)
				assert.Equal(t, r.msg.Text, msg.Text)
				assert.Equal(t, r.msg.HTML, msg.HTML)
				return r.sendErr
			}

			def := workflow.SendEmailWorkflow(senderFake)
			engine := newExecEngine(fs, workflow.Config{}, def)

			job := workflow.NewSendEmailJob("trace-email-1", r.msg)
			raw, err := json.Marshal(job.Payload())
			require.NoError(t, err)

			entity := seed(t, fs, def.Name, def.Steps[0].Name(), string(raw), r.retryCount)
			require.NoError(t, workflow.NewExecutor(engine, fs).Execute(ctx, entity))

			assert.Equal(t, r.wantTextCalls, senderFake.SendTextCallCount())
			assert.Equal(t, r.wantHTMLCalls, senderFake.SendHTMLCallCount())

			stored := fs.entities[entity.ID]
			assert.Equal(t, r.wantStatus, stored.Status)

			var persisted workflow.SendEmailPayload
			require.NoError(t, json.Unmarshal(stored.Payload, &persisted))
			assert.Equal(t, r.wantTextAfter, persisted.Text)
			assert.Equal(t, r.wantHTMLAfter, persisted.HTML)
		})
	}
}
