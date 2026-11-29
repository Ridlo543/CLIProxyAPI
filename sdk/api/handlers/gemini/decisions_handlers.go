package gemini

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

// Decisions handles POST /v1beta/decisions for Google GenAI SDK and native
// Decisions API callers.
func (h *GeminiAPIHandler) Decisions(c *gin.Context) {
	rawJSON, errRead := handlers.ReadRequestBody(c)
	if errRead != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(errRead, http.StatusBadRequest), handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Invalid request: %v", errRead),
				Type:    "invalid_request_error",
			},
		})
		return
	}
	if !ojson.ValidBytes(rawJSON) {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "invalid JSON body",
				Type:    "invalid_request_error",
			},
		})
		return
	}

	root := util.ParseGJSONBytesNoCopy(rawJSON)
	rawModel := strings.Clone(strings.TrimSpace(root.Get("model").String()))
	if rawModel == "" {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "model is required",
				Type:    "invalid_request_error",
			},
		})
		return
	}
	modelName := normalizeGeminiModelResourceName(rawModel)
	if modelName != rawModel {
		if updated, errSet := ojson.SetBytes(rawJSON, "model", modelName); errSet == nil {
			rawJSON = updated
		}
	}

	if streamNode := root.Get("stream"); streamNode.Exists() {
		if !streamNode.IsBool() {
			c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "stream must be a boolean",
					Type:    "invalid_request_error",
				},
			})
			return
		}
		if streamNode.Bool() {
			c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: modelName + " does not stream; call the same request with stream=false",
					Type:    "invalid_request_error",
				},
			})
			return
		}
	}

	c.Header("Content-Type", "application/json")
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, h.HandlerType(), modelName, rawJSON, h.GetAlt(c))
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cliCancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = c.Writer.Write(resp)
	c.Writer.Flush()
	cliCancel()
}
