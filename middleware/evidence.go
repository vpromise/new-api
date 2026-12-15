package middleware

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func CaptureEvidence(c *gin.Context) {
	codec := service.Evidence
	if codec == nil || c.Request.Method != "POST" {
		c.Next()
		return
	}
	completed := false
	defer func() {
		if c.GetInt("token_id") <= 0 {
			return
		}
		if err := codec.Record(c, !completed); err != nil {
			common.SysError("failed to persist request evidence " + c.GetString(common.RequestIdKey))
		}
	}()
	c.Next()
	completed = true
}
