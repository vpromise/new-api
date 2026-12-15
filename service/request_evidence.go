package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// StreamDelivery describes the gateway boundary. A successful flush is not
// an acknowledgement by the final client behind a reverse proxy.
type StreamDelivery struct {
	UpstreamError bool   `json:"upstream_error,omitempty"`
	ProtocolError string `json:"protocol_error,omitempty"`
	UpstreamStop  bool   `json:"upstream_stop"`
	Gateway       string `json:"gateway"`
	Disconnected  bool   `json:"disconnected"`
	FirstFrameMS  *int64 `json:"first_frame_ms,omitempty"`
	FirstTextMS   *int64 `json:"first_text_ms,omitempty"`
	LastFrameMS   *int64 `json:"last_frame_ms,omitempty"`
	MaxGapMS      int64  `json:"max_gap_ms"`
	Display       string `json:"display,omitempty"`
}

type EvidenceDetail struct {
	Delivery  *StreamDelivery   `json:"delivery,omitempty"`
	Category  string            `json:"category,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	End       string            `json:"end,omitempty"`
	Attempts  []EvidenceAttempt `json:"attempts,omitempty"`
	BodyMAC   string            `json:"body_mac,omitempty"`
	Bytes     int64             `json:"bytes"`
	Quota     *int              `json:"quota,omitempty"`
	Waived    bool              `json:"waived"`
	Estimated bool              `json:"estimated"`
	Prewarm   bool              `json:"prewarm"`
}
type EvidenceAttempt struct {
	Sequence int    `json:"sequence"`
	Channel  int    `json:"channel"`
	ID       string `json:"id,omitempty"`
	Status   int    `json:"status"`
}

type EvidenceCodec struct {
	aead   cipher.AEAD
	macKey []byte
}

var Evidence *EvidenceCodec

func InitEvidence() error {
	file := os.Getenv("REQUEST_EVIDENCE_KEY_FILE")
	if file == "" {
		return nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	Evidence, err = NewEvidenceCodec(b)
	return err
}

func NewEvidenceCodec(key []byte) (*EvidenceCodec, error) {
	if len(key) != 32 {
		return nil, errors.New("evidence requires a 32-byte key")
	}
	derive := func(purpose string) []byte {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(purpose))
		return mac.Sum(nil)
	}
	block, err := aes.NewCipher(derive("request-evidence-v1"))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &EvidenceCodec{aead, derive("request-fingerprint-v1")}, nil
}

func (codec *EvidenceCodec) Open(e model.RequestEvidence) (EvidenceDetail, error) {
	var detail EvidenceDetail
	raw, err := base64.StdEncoding.DecodeString(e.Sealed)
	if err != nil {
		return detail, err
	}
	data, err := codec.aead.Open(nil, nil, raw, []byte(e.RequestID))
	if err != nil {
		return detail, err
	}
	err = common.Unmarshal(data, &detail)
	return detail, err
}

func RecordEvidenceAttempt(c *gin.Context, id string, status int) {
	if Evidence == nil {
		return
	}
	attempts, _ := c.Get("evidence_attempts")
	list, _ := attempts.([]EvidenceAttempt)
	if len(id) > 128 {
		id = ""
	}
	c.Set("evidence_attempts", append(list, EvidenceAttempt{Sequence: len(list) + 1, Channel: c.GetInt("channel_id"), ID: id, Status: status}))
}

// Restrict the fingerprint to the body already buffered for relay. Never
// initiate a read of an unconsumed body after authentication or a rate limit.
func (codec *EvidenceCodec) Record(c *gin.Context, panicked bool) error {
	e := model.RequestEvidence{CreatedAt: time.Now().Unix(), RequestID: c.GetString(common.RequestIdKey), UserID: c.GetInt("id"), TokenID: c.GetInt("token_id"), ChannelID: c.GetInt("channel_id"), Route: c.FullPath(), Status: c.Writer.Status(), Result: "normal"}
	if e.RequestID == "" {
		e.RequestID = common.NewRequestId()
	}
	d := EvidenceDetail{Prewarm: c.GetBool("responses_prewarm")}
	attempts, _ := c.Get("evidence_attempts")
	d.Attempts, _ = attempts.([]EvidenceAttempt)
	if v, ok := c.Get(common.KeyBodyStorage); ok {
		if b, ok := v.(common.BodyStorage); ok {
			d.Bytes = b.Size()
			if reader, err := b.NewReader(); err == nil {
				mac := hmac.New(sha256.New, codec.macKey)
				if n, err := io.Copy(mac, reader); err == nil && n == d.Bytes {
					d.BodyMAC = hex.EncodeToString(mac.Sum(nil))
				}
				reader.Close()
			}
			if e.Route == "/v1/messages" {
				fields, err := common.ReadBodyJSONFields(b, "max_tokens")
				d.Prewarm = err == nil && len(fields) == 1 && fields[0].Raw == "0"
			}
		}
	}
	p, _ := common.GetContextKeyType[*model.RecordConsumeLogParams](c, constant.ContextKeyConsumeLog)
	var stream gjson.Result
	if e.ChannelID > 0 {
		e.Model = c.GetString("original_model")
	}
	if p != nil {
		e.Input, e.Output = &p.PromptTokens, &p.CompletionTokens
		d.Quota = &p.Quota
		e.Model = p.ModelName

		other := gjson.Parse(p.Other.JSONString())
		stream = other.Get("stream_status")
		d.End = stream.Get("end_reason").Str
		a := other.Get("admin_info")
		d.Waived = a.Get("claude_refusal_waived_quota").Int() > 0
		d.Estimated = a.Get("claude_diagnostics.estimated").Bool() || a.Get("local_count_tokens").Bool()
		switch a.Get("usage_billing_path").Str {
		case usageBillingPathLocal, usageBillingPathOpenAIEstimated, usageBillingPathAnthropicEstimated, usageBillingPathGeminiEstimated:
			d.Estimated = true
		}
		d.Category = a.Get("claude_diagnostics.stop_details.category").Str
	}
	if len(e.Model) > 255 {
		e.Model = ""
	}
	if panicked {
		e.Status = 500
	}
	classifyEvidence(c, &e, &d, stream)
	payload, err := common.Marshal(d)
	if err != nil {
		return err
	}
	e.Sealed = base64.StdEncoding.EncodeToString(codec.aead.Seal(nil, nil, payload, []byte(e.RequestID)))
	return e.Store()
}

func classifyEvidence(c *gin.Context, e *model.RequestEvidence, d *EvidenceDetail, stream gjson.Result) {
	reason := common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason)
	status, _ := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
	terminal := status.OutcomeSnapshot()
	d.Delivery, _ = common.GetContextKeyType[*StreamDelivery](c, constant.ContextKeyStreamDelivery)
	if terminal.EndReason != "" {
		d.End = string(terminal.EndReason)
	}
	if isPolicyCode(terminal.ErrorCode) || isPolicyCode(terminal.IncompleteReason) {
		reason = "content_policy_violation"
	}
	switch {
	case reason == "claude_stop_reason=refusal" || reason == "openai_finish_reason=content_filter" || reason == "openai_refusal" || reason == "content_policy_violation":
		e.Result = "refusal"
		d.Reason = reason
		if d.Category == "reasoning_extraction" || d.Category == "frontier_llm" {
			e.Result = "review"
		}
	case strings.HasPrefix(reason, "gemini_block_reason=") && reason != "gemini_block_reason=" && reason != "gemini_block_reason=BLOCK_REASON_UNSPECIFIED":
		e.Result = "refusal"
		d.Reason = "gemini_block_reason"
		switch category := strings.TrimPrefix(reason, "gemini_block_reason="); category {
		case "SAFETY", "BLOCKLIST", "PROHIBITED_CONTENT", "IMAGE_SAFETY", "OTHER":
			d.Category = category
		}
	case d.Delivery != nil && d.Delivery.UpstreamError:
		e.Result = "failure"
		d.Reason = c.GetString("evidence_error")
		if d.Reason == "" {
			d.Reason = "upstream_error"
		}
	case d.Delivery != nil && d.Delivery.Gateway != "flushed":
		e.Result = "interrupted"
		d.Reason = d.Delivery.Gateway
		if d.Delivery.ProtocolError != "" {
			d.Reason = d.Delivery.ProtocolError
		} else if d.Reason == "incomplete" {
			switch d.End {
			case "timeout", "client_gone", "scanner_error", "ping_fail":
				d.Reason = d.End
			default:
				d.Reason = "missing_terminal_event"
			}
		}
	case d.End == "client_gone" || d.End == "timeout" || stream.Get("response_status").Str == "cancelled" || terminal.Response == relaycommon.ResponseOutcomeCancelled:
		e.Result = "interrupted"
	case e.Status >= 400 || c.GetBool("relay_failed") || stream.Get("response_status").Str == "failed" || terminal.Response == relaycommon.ResponseOutcomeFailed:
		e.Result = "failure"
		d.Reason = c.GetString("evidence_error")
	case terminal.ExpectsTerminal && terminal.Response == relaycommon.ResponseOutcomeUnknown && terminal.EndReason != relaycommon.StreamEndReasonDone:
		e.Result = "interrupted"
		d.Reason = "missing_terminal_event"
	case stream.Get("status").Str == "error" || terminal.HasErrors:
		e.Result = "interrupted"
	case !d.Prewarm && (e.Route == "/v1/messages" || e.Route == "/v1/responses" || strings.HasSuffix(e.Route, "/completions")) && (e.Output == nil || *e.Output == 0):
		e.Result = "zero"
	}
	charged := d.Quota != nil && *d.Quota > 0
	if e.Result == "interrupted" && charged {
		e.Result = "charged_interruption"
	}
	if d.Delivery != nil && d.Delivery.Gateway != "flushed" && (e.Result == "refusal" || e.Result == "review" || e.Result == "failure" && charged) {
		e.Interruption = "interrupted"
		if charged {
			e.Interruption = "charged_interruption"
		}
	}
}
func isPolicyCode(code string) bool {
	return code == "content_policy_violation" || code == "content_filter" || code == "safety"
}

// ObserveOpenAIRefusal inspects only protocol fields, never output prose or a caller's prompt.
func ObserveOpenAIRefusal(c *gin.Context, raw []byte, event string) {
	if c == nil {
		return
	}
	mark := func() { common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_refusal") }
	switch event {
	case "error", "response.error":
		for _, path := range []string{"code", "error.code", "response.error.code"} {
			if isPolicyCode(ojson.GetBytesNoCopy(raw, path).Str) {
				common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "content_policy_violation")
				return
			}
		}
	case "response.output_item.added", "response.output_item.done":
		for _, part := range ojson.GetBytesNoCopy(raw, "item.content").Array() {
			if part.Get("type").Str == "refusal" {
				mark()
				return
			}
		}
	case "response.refusal.delta", "response.refusal.done":
		mark()
	case "response.content_part.added", "response.content_part.done":
		if ojson.GetBytesNoCopy(raw, "part.type").Str == "refusal" {
			mark()
		}
	case "chat":
		for _, v := range ojson.GetBytesNoCopy(raw, "choices").Array() {
			if v.Get("finish_reason").Str == "content_filter" {
				common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
			} else if v.Get("message.refusal").Str != "" || v.Get("delta.refusal").Str != "" {
				mark()
			}
		}
	case "", "response.done", "response.completed", "response.incomplete", "response.failed":
		prefix := ""
		if event != "" {
			prefix = "response."
		}
		if isPolicyCode(ojson.GetBytesNoCopy(raw, prefix+"incomplete_details.reason").Str) || isPolicyCode(ojson.GetBytesNoCopy(raw, prefix+"error.code").Str) {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "content_policy_violation")
			return
		}
		for _, item := range ojson.GetBytesNoCopy(raw, prefix+"output").Array() {
			for _, part := range item.Get("content").Array() {
				if part.Get("type").Str == "refusal" {
					mark()
					return
				}
			}
		}
	}
}
