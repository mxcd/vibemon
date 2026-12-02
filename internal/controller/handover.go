package controller

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/govengers/auth"
	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/authorization"
	"github.com/mxcd/vibemon/internal/service"
)

// The routes `vibemon handover` sends a Mac's accounts to and asks after a lost answer.
const (
	HandoverPath       = BasePath + "/handover"
	HandoverStatusPath = BasePath + "/handover/status"
)

// maximumHandoverBytes bounds a handover: two weeks of history of a few accounts is a few MiB.
const maximumHandoverBytes = 64 << 20

// HandoverController takes a Mac's handover. Plain routes, not livewire mutations: the body is far
// above the engine's limit and carries credentials, which no idempotency record may keep.
type HandoverController struct {
	handovers *service.HandoverService
}

// NewHandoverController builds the controller.
func NewHandoverController(handovers *service.HandoverService) (*HandoverController, error) {
	if handovers == nil {
		return nil, errors.New("controller: NewHandoverController needs the HandoverService")
	}
	return &HandoverController{handovers: handovers}, nil
}

type receiptItem struct {
	Key  string `json:"key"`
	Held bool   `json:"held"`
	Kept bool   `json:"kept,omitempty"`
}

type receiptAnswer struct {
	Transfer       string        `json:"transfer"`
	Accounts       []receiptItem `json:"accounts"`
	Samples        int           `json:"samples"`
	OwnershipError string        `json:"ownershipError,omitempty"`
	HistoryError   string        `json:"historyError,omitempty"`
	AuditError     string        `json:"auditError,omitempty"`
}

// Handle answers 200 with a receipt once the vault holds the accounts: the Mac forgets exactly the
// keys it names. A refusal (403 another user's account, 400 a bundle it cannot read) holds nothing.
func (c *HandoverController) Handle(ginContext *gin.Context) {
	if err := authorization.CanWrite()(ginContext.Request.Context()); err != nil {
		auth.WriteError(ginContext.Writer, err)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(ginContext.Writer, ginContext.Request.Body, maximumHandoverBytes))
	if err != nil {
		writeRefusal(ginContext, livewire.Invalid(map[string]string{"body": "unreadable or above 64 MiB"}))
		return
	}
	receipt, err := c.handovers.Import(ginContext.Request.Context(), raw)
	if err != nil {
		writeRefusal(ginContext, responseError(err))
		return
	}
	answer := receiptAnswer{Transfer: receipt.Transfer, Samples: receipt.Samples, OwnershipError: receipt.OwnershipError,
		HistoryError: receipt.HistoryError, AuditError: receipt.AuditError}
	for _, filed := range receipt.Accounts {
		answer.Accounts = append(answer.Accounts, receiptItem{Key: filed.Key, Held: true, Kept: filed.Kept})
	}
	ginContext.JSON(http.StatusOK, answer)
}

// Status answers which of the keys the server holds from the transfer the caller names.
func (c *HandoverController) Status(ginContext *gin.Context) {
	if err := authorization.CanWrite()(ginContext.Request.Context()); err != nil {
		auth.WriteError(ginContext.Writer, err)
		return
	}
	var asked struct {
		Transfer string   `json:"transfer"`
		Keys     []string `json:"keys"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(ginContext.Writer, ginContext.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&asked); err != nil {
		writeRefusal(ginContext, livewire.Invalid(map[string]string{"keys": "a list of account keys"}))
		return
	}
	held, err := c.handovers.HeldBy(ginContext.Request.Context(), asked.Transfer, asked.Keys)
	if err != nil {
		writeRefusal(ginContext, responseError(err))
		return
	}
	if held == nil {
		held = []string{}
	}
	ginContext.JSON(http.StatusOK, map[string][]string{"held": held})
}

func writeRefusal(ginContext *gin.Context, err error) {
	var authError *auth.Error
	if errors.As(err, &authError) {
		auth.WriteError(ginContext.Writer, err)
		return
	}
	status, body := livewire.ResponseFor(err)
	ginContext.JSON(status, body)
}
