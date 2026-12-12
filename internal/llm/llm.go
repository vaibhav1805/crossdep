// Package llm is the one place crossdep talks to a language model. It is
// provider-agnostic: the Anthropic Messages API (directly, through a gateway
// or on Amazon Bedrock) or any command that reads a prompt on stdin and
// prints the answer. Nothing here holds a key; credentials come from the
// environment the provider's own SDK already reads.
package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/bedrock"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Client completes one prompt.
type Client interface {
	// Complete sends a system prompt and one user message and returns the text answer.
	Complete(ctx context.Context, system, user string) (string, error)
	// Name says which provider and model answered, for the docs' provenance.
	Name() string
}

// Environment variables read by FromEnv.
const (
	EnvProvider = "CROSSDEP_LLM"         // anthropic (default), bedrock, command
	EnvModel    = "CROSSDEP_MODEL"       // model id; required for anthropic and bedrock
	EnvCommand  = "CROSSDEP_LLM_COMMAND" // for provider=command: a shell command
	EnvEffort   = "CROSSDEP_EFFORT"      // optional: low, medium, high, xhigh, max
	EnvMaxOut   = "CROSSDEP_MAX_TOKENS"  // optional output cap, default 32000
)

// ErrNotConfigured means no provider settings were found.
var ErrNotConfigured = errors.New("no model configured: set CROSSDEP_MODEL plus ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN or ANTHROPIC_PROFILE (ANTHROPIC_BASE_URL for a gateway); or CROSSDEP_LLM=bedrock with AWS credentials; or CROSSDEP_LLM=command with CROSSDEP_LLM_COMMAND")

// FromEnv builds a client from the environment.
//
//	CROSSDEP_LLM=anthropic  uses ANTHROPIC_API_KEY or ANTHROPIC_AUTH_TOKEN and,
//	                        for a gateway, ANTHROPIC_BASE_URL (read by the SDK)
//	CROSSDEP_LLM=bedrock    uses AWS_REGION and the AWS credential chain, or
//	                        AWS_BEARER_TOKEN_BEDROCK
//	CROSSDEP_LLM=command    runs CROSSDEP_LLM_COMMAND with the prompt on stdin
func FromEnv(ctx context.Context) (Client, error) {
	provider := strings.ToLower(strings.TrimSpace(os.Getenv(EnvProvider)))
	model := strings.TrimSpace(os.Getenv(EnvModel))
	switch provider {
	case "command":
		cmd := strings.TrimSpace(os.Getenv(EnvCommand))
		if cmd == "" {
			return nil, fmt.Errorf("CROSSDEP_LLM=command needs CROSSDEP_LLM_COMMAND")
		}
		return &Command{Shell: cmd, Timeout: 15 * time.Minute}, nil
	case "bedrock":
		if model == "" {
			return nil, ErrNotConfigured
		}
		mc, err := bedrock.NewMantleClient(ctx, bedrock.MantleClientConfig{})
		if err != nil {
			return nil, fmt.Errorf("bedrock: %w", err)
		}
		return &Anthropic{svc: mc.Messages, model: model, provider: "bedrock", effort: os.Getenv(EnvEffort), maxOut: maxOut()}, nil
	case "", "anthropic":
		if model == "" {
			return nil, ErrNotConfigured
		}
		if os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" && os.Getenv("ANTHROPIC_PROFILE") == "" {
			return nil, ErrNotConfigured
		}
		c := anthropic.NewClient(option.WithMaxRetries(4))
		return &Anthropic{svc: c.Messages, model: model, provider: "anthropic", effort: os.Getenv(EnvEffort), maxOut: maxOut()}, nil
	}
	return nil, fmt.Errorf("unknown CROSSDEP_LLM %q (want anthropic, bedrock or command)", provider)
}

func maxOut() int64 {
	var n int64
	if _, err := fmt.Sscan(os.Getenv(EnvMaxOut), &n); err == nil && n > 0 {
		return n
	}
	return 32000
}

// Anthropic calls the Messages API through the official SDK.
type Anthropic struct {
	svc      anthropic.MessageService
	model    string
	provider string
	effort   string
	maxOut   int64
}

func (a *Anthropic) Name() string { return a.provider + ":" + a.model }

// Complete streams the answer so long outputs never hit request timeouts.
func (a *Anthropic) Complete(ctx context.Context, system, user string) (string, error) {
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(a.model),
		MaxTokens: a.maxOut,
		System:    []anthropic.TextBlockParam{{Text: system, CacheControl: anthropic.NewCacheControlEphemeralParam()}},
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(user))},
	}
	if a.effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(a.effort)}
	}
	stream := a.svc.NewStreaming(ctx, params)
	msg := anthropic.Message{}
	for stream.Next() {
		if err := msg.Accumulate(stream.Current()); err != nil {
			return "", err
		}
	}
	if err := stream.Err(); err != nil {
		var apierr *anthropic.Error
		if errors.As(err, &apierr) {
			switch apierr.StatusCode {
			case 401, 403:
				return "", fmt.Errorf("model provider refused the credentials (%d); check the key or token", apierr.StatusCode)
			case 404:
				return "", fmt.Errorf("model %q not found at this provider (%d)", a.model, apierr.StatusCode)
			case 429:
				return "", fmt.Errorf("rate limited after retries (%d)", apierr.StatusCode)
			}
		}
		return "", err
	}
	switch msg.StopReason {
	case anthropic.StopReasonRefusal:
		return "", fmt.Errorf("the model declined this request (%s)", msg.StopDetails.Category)
	case anthropic.StopReasonMaxTokens:
		return "", fmt.Errorf("the answer hit the %d-token output cap; raise CROSSDEP_MAX_TOKENS or lower the reading budget", a.maxOut)
	}
	var sb strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			sb.WriteString(t.Text)
		}
	}
	return sb.String(), nil
}

// Command runs a shell command with the prompt on stdin. It lets any CLI or
// local model act as the provider. The system prompt and the user message are
// joined with a separator line.
type Command struct {
	Shell   string
	Timeout time.Duration
}

func (c *Command) Name() string { return "command" }

func (c *Command) Complete(ctx context.Context, system, user string) (string, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", c.Shell)
	cmd.Stdin = strings.NewReader(system + "\n\n---\n\n" + user)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("model command failed: %v: %s", err, strings.TrimSpace(lastLine(errb.String())))
	}
	return out.String(), nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// Func adapts a function, for tests and for callers that embed their own model.
type Func struct {
	Label string
	Fn    func(ctx context.Context, system, user string) (string, error)
}

func (f Func) Name() string { return f.Label }
func (f Func) Complete(ctx context.Context, system, user string) (string, error) {
	return f.Fn(ctx, system, user)
}
