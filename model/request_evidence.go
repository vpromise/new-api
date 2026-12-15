package model

import (
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const EvidenceWindow = 15 * 24 * time.Hour

// RequestEvidence lives in the primary store independently of log deletion.
// The searchable index has no request content. Details are sealed separately.
type RequestEvidence struct {
	ID        int64  `json:"id"`
	CreatedAt int64  `json:"created_at" gorm:"index;index:idx_evidence_recent,priority:3"`
	RequestID string `json:"request_id" gorm:"type:varchar(64);uniqueIndex"`
	UserID    int    `json:"user_id" gorm:"index"`
	TokenID   int    `json:"token_id" gorm:"index:idx_evidence_recent,priority:1"`
	ChannelID int    `json:"channel_id"`
	Route     string `json:"route" gorm:"type:varchar(128)"`
	Model     string `json:"model" gorm:"type:varchar(255)"`
	Status    int    `json:"status"`
	Result    string `json:"result" gorm:"type:varchar(24);index;index:idx_evidence_recent,priority:2"`
	Input     *int   `json:"input"`
	Output    *int   `json:"output"`
	// Preserve refusal/review as the primary result even when delivery also failed.
	Interruption string `json:"interruption,omitempty" gorm:"type:varchar(24)"`
	Sealed       string `json:"-" gorm:"type:text"`
}

// Serialize refusal decisions per token. SQLite acquires its write lock
// on INSERT, before checking the ten-minute window. Other requests never
// contend on the token row for evidence processing.
func (e *RequestEvidence) Store() error {
	if e.TokenID <= 0 || (e.Result != "refusal" && e.Result != "review") {
		return DB.Create(e).Error
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			var token Token
			if err := lockForUpdate(tx).Unscoped().Select("id").Where("id = ?", e.TokenID).Limit(1).Find(&token).Error; err != nil {
				return err
			}
		}
		if err := tx.Create(e).Error; err != nil {
			return err
		}
		if e.Result == "review" {
			return nil
		}
		var count int64
		if err := tx.Model(&RequestEvidence{}).Where("token_id = ? AND result IN ? AND created_at >= ?", e.TokenID, []string{"refusal", "review"}, e.CreatedAt-600).Count(&count).Error; err != nil {
			return err
		}
		if count < 3 {
			return nil
		}
		return tx.Model(e).Update("result", "review").Error
	})
}

func VisibleEvidence(role int) *gorm.DB {
	q := DB.Model(&RequestEvidence{}).Where("created_at >= ?", time.Now().Add(-EvidenceWindow).Unix())
	if role == common.RoleRootUser {
		return q
	}
	if role != common.RoleAdminUser {
		return q.Where("1=0")
	}
	return q.Where("user_id IN (?)", DB.Model(&User{}).Select("id").Where("role < ?", common.RoleRootUser))
}

var ErrInvalidEvidenceResult = errors.New("invalid result")

func ListEvidence(result, requestID string, token int, before int64, role int) ([]RequestEvidence, error) {
	var rows []RequestEvidence
	q := VisibleEvidence(role).Omit("sealed")
	switch result {
	case "alerts":
		q = q.Where("result <> ?", "normal")
	case "refusal":
		q = q.Where("result IN ?", []string{"refusal", "review"})
	case "interrupted":
		kinds := []string{"interrupted", "charged_interruption"}
		q = q.Where("(result IN ? OR interruption IN ?)", kinds, kinds)
	case "charged_interruption":
		q = q.Where("(result = ? OR interruption = ?)", result, result)
	case "review", "zero", "failure", "normal":
		q = q.Where("result = ?", result)
	case "":
	default:
		return nil, ErrInvalidEvidenceResult
	}
	if requestID != "" {
		q = q.Where("request_id = ?", requestID)
	}
	if token > 0 {
		q = q.Where("token_id = ?", token)
	}
	if before > 0 {
		q = q.Where("id < ?", before)
	}
	err := q.Order("id DESC").Limit(51).Find(&rows).Error
	return rows, err
}

func ExpireEvidence(now time.Time) error {
	cutoff := now.Add(-EvidenceWindow).Unix()
	for {
		var ids []int64
		if err := DB.Model(&RequestEvidence{}).Where("created_at < ?", cutoff).Limit(300).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		if err := DB.Where("created_at < ?", cutoff).Delete(&RequestEvidence{}, ids).Error; err != nil {
			return err
		}
		if len(ids) < 300 {
			return nil
		}
	}
}

func StartEvidenceCleanup() {
	go func() {
		for {
			if err := ExpireEvidence(time.Now()); err != nil {
				common.SysError(common.LogText("request evidence expiration failed"))
			}
			time.Sleep(time.Hour)
		}
	}()
}

// AttachEvidenceResults uses one indexed lookup for the current admin page.
// No extra data is loaded on the self, token or export paths.
func AttachEvidenceResults(logs []*Log, role int) error {
	ids := make([]string, 0, len(logs))
	for _, entry := range logs {
		if entry.Type == LogTypeConsume && entry.RequestId != "" {
			ids = append(ids, entry.RequestId)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var results []RequestEvidence
	if err := VisibleEvidence(role).Select("request_id", "result", "interruption").Where("request_id IN ?", ids).Find(&results).Error; err != nil {
		return err
	}
	byID := make(map[string]string, len(results))
	for _, item := range results {
		byID[item.RequestID] = item.Result
		if item.Interruption == "charged_interruption" {
			byID[item.RequestID] = item.Interruption
		}
	}
	for _, entry := range logs {
		if entry.Type == LogTypeConsume {
			entry.Risk = byID[entry.RequestId]
		}
	}
	return nil
}
