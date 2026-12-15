package controller

import (
	"strconv"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func EvidenceIndex(c *gin.Context) {
	if service.Evidence == nil {
		c.JSON(200, gin.H{"success": true, "data": []model.RequestEvidence{}, "enabled": false})
		return
	}
	token, err := strconv.Atoi(c.DefaultQuery("token_id", "0"))
	before, err2 := strconv.ParseInt(c.DefaultQuery("before", "0"), 10, 64)
	if err != nil || err2 != nil || token < 0 || before < 0 {
		c.AbortWithStatus(400)
		return
	}
	rows, err := model.ListEvidence(c.Query("result"), c.Query("request_id"), token, before, c.GetInt("role"))
	if err != nil {
		c.AbortWithStatus(400)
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
		c.AbortWithStatus(404)
		return
	}
	detail, err := service.Evidence.Open(e)
	auditErr := model.RecordAuditLogChecked(c, model.AuditLog{UserId: c.GetInt("id"), ActorRole: c.GetInt("role"), Category: model.AuditCategorySecurity, Action: "request_evidence.read", Content: e.RequestID, Success: err == nil})
	if err != nil || auditErr != nil {
		c.AbortWithStatus(500)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": detail})
}
