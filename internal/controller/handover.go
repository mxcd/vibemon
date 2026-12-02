package controller

import (
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/govengers/auth"
	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/authorization"
	"github.com/mxcd/vibemon/internal/service"
)

// HandoverPath is the route `vibemon handover` sends a Mac's accounts to.
const HandoverPath = BasePath + "/handover"

// maximumHandoverBytes bounds a handover: two weeks of history of a few accounts is a few MiB.
const maximumHandoverBytes = 64 << 20

// HandoverController takes a Mac's handover. It is a plain route, not a livewire mutation: its body
// is far above the engine's limit and carries credentials, which no idempotency record may keep.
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

type handoverAnswer struct {
	Accounts []string `json:"accounts"`
	Samples  int      `json:"samples"`
}

// Handle answers 200 with the filed account keys once the vault holds them: the Mac forgets them
// only then.
func (c *HandoverController) Handle(ginContext *gin.Context) {
	if err := authorization.CanWrite()(ginContext.Request.Context()); err != nil {
		auth.WriteError(ginContext.Writer, err)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(ginContext.Writer, ginContext.Request.Body, maximumHandoverBytes))
	if err != nil {
		status, body := livewire.ResponseFor(livewire.Invalid(map[string]string{"body": "unreadable or above 64 MiB"}))
		ginContext.JSON(status, body)
		return
	}
	result, err := c.handovers.Import(ginContext.Request.Context(), raw)
	if err != nil {
		status, body := livewire.ResponseFor(responseError(err))
		ginContext.JSON(status, body)
		return
	}
	ginContext.JSON(http.StatusOK, handoverAnswer{Accounts: result.Accounts, Samples: result.Samples})
}
