package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func EvidenceIndex(c *gin.Context) {
	if service.Evidence == nil {
		c.JSON(200, gin.H{"success": true, "data": []model.RequestEvidence{}, "enabled": false})
		return
	}
	token, err := strconv.Atoi(c.DefaultQuery("token_id", "0"))
	before, err2 := strconv.ParseInt(c.DefaultQuery("before", "0"), 10, 64)
	if err != nil || err2 != nil || token < 0 || (token == 0 && c.Request.URL.Query().Has("token_id")) || before < 0 || len(c.Query("request_id")) > 64 {
		c.AbortWithStatus(400)
		return
	}
	rows, err := model.ListEvidence(c.Query("result"), c.Query("request_id"), token, before, c.GetInt("role"))
	if errors.Is(err, model.ErrInvalidEvidenceResult) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": rows, "enabled": true})
}

func EvidenceDetail(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if service.Evidence == nil || err != nil || id <= 0 {
		c.AbortWithStatus(404)
		return
	}
	var e model.RequestEvidence
	if err := model.VisibleEvidence(c.GetInt("role")).First(&e, id).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.AbortWithStatus(404)
		return
	}
	detail, err := service.Evidence.Open(e)
	status := http.StatusOK
	if err != nil {
		status = http.StatusInternalServerError
	}
	auditErr := model.RecordAuditLogChecked(c, model.AuditLog{Status: status, UserId: c.GetInt("id"), ActorRole: c.GetInt("role"), Category: model.AuditCategorySecurity, Action: "request_evidence.read", Content: e.RequestID, Success: err == nil})
	if err != nil || auditErr != nil {
		c.AbortWithStatus(500)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": detail})
}
