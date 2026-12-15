package middleware

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func CaptureEvidence(c *gin.Context) {
	codec := service.Evidence
	if codec == nil {
		c.Next()
		return
	}
	completed := false
	defer func() {
		// Each Responses create runs through its own scoped middleware.
		if c.Request.Method == "GET" && c.FullPath() == "/v1/responses" && c.Writer.Status() < 400 {
			return
		}
		if c.GetInt("token_id") <= 0 {
			return
		}
		if err := codec.Record(c, !completed); err != nil {
			common.SysError(common.LogText("failed to persist request evidence %s", c.GetString(common.RequestIdKey)))
		}
	}()
	c.Next()
	completed = true
}
