package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	VideoOrderQuoted            = "quoted"
	VideoOrderReserved          = "reserved"
	VideoOrderDispatching       = "dispatching"
	VideoOrderAcceptanceUnknown = "acceptance_unknown"
	VideoOrderAccepted          = "accepted"
	VideoOrderVerifying         = "verifying"
	VideoOrderReady             = "ready"
	VideoOrderFailed            = "failed"
	VideoOrderRefunded          = "refunded"
	VideoOrderExpired           = "expired"
)

var videoOrderTransitions = map[string][]string{
	VideoOrderQuoted:            {VideoOrderReserved, VideoOrderFailed, VideoOrderExpired},
	VideoOrderReserved:          {VideoOrderDispatching, VideoOrderFailed, VideoOrderRefunded, VideoOrderExpired},
	VideoOrderDispatching:       {VideoOrderAcceptanceUnknown, VideoOrderAccepted, VideoOrderFailed, VideoOrderRefunded, VideoOrderExpired},
	VideoOrderAcceptanceUnknown: {VideoOrderAccepted, VideoOrderVerifying, VideoOrderFailed, VideoOrderRefunded, VideoOrderExpired},
	VideoOrderAccepted:          {VideoOrderVerifying, VideoOrderReady, VideoOrderFailed, VideoOrderRefunded, VideoOrderExpired},
	VideoOrderVerifying:         {VideoOrderReady, VideoOrderFailed, VideoOrderRefunded, VideoOrderExpired},
	VideoOrderReady:             {VideoOrderRefunded},
	VideoOrderFailed:            {VideoOrderRefunded},
	VideoOrderExpired:           {VideoOrderRefunded},
	VideoOrderRefunded:          nil,
}

// VideoOrder records one managed video submission independently of whether
// the vendor has returned a task id. Existing task rows remain the execution
// record; this row owns idempotency, the quoted ceiling, and recovery.
type VideoOrder struct {
	ID               int64  `json:"id" gorm:"primaryKey"`
	PublicID         string `json:"public_id" gorm:"type:varchar(80);uniqueIndex"`
	UserID           int    `json:"user_id" gorm:"index"`
	TokenID          int    `json:"token_id" gorm:"index"`
	GroupName        string `json:"group_name" gorm:"column:group_name;type:varchar(64);index"`
	ModelName        string `json:"model_name" gorm:"type:varchar(255);index"`
	Operation        string `json:"operation" gorm:"type:varchar(64)"`
	IdempotencyScope string `json:"-" gorm:"type:varchar(64);uniqueIndex"`
	RequestDigest    string `json:"-" gorm:"type:varchar(64)"`
	QuoteRevision    string `json:"quote_revision" gorm:"type:varchar(128)"`
	SpecDigest       string `json:"-" gorm:"type:varchar(64)"`
	HoldQuota        int    `json:"hold_quota"`
	CapQuota         int    `json:"cap_quota"`
	FinalQuota       *int   `json:"final_quota,omitempty"`
	Phase            string `json:"phase" gorm:"type:varchar(32);index"`
	Revision         int    `json:"revision"`
	TaskPK           *int64 `json:"task_pk,omitempty" gorm:"uniqueIndex"`
	DeadlineAt       int64  `json:"deadline_at" gorm:"index"`
	CreatedAt        int64  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt        int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

func (VideoOrder) TableName() string { return "video_orders" }

// VideoOrderEvent is the idempotency receipt for one funding or delivery
// transition. The same order and event key can be recorded once.
type VideoOrderEvent struct {
	ID        int64  `json:"id" gorm:"primaryKey"`
	OrderPK   int64  `json:"order_pk" gorm:"uniqueIndex:idx_video_order_event"`
	EventKey  string `json:"event_key" gorm:"type:varchar(128);uniqueIndex:idx_video_order_event"`
	Phase     string `json:"phase" gorm:"type:varchar(32)"`
	Quota     int    `json:"quota"`
	CreatedAt int64  `json:"created_at" gorm:"autoCreateTime"`
}

func (VideoOrderEvent) TableName() string { return "video_order_events" }

// VideoOrderScope binds an idempotency key to its caller and operation.
// Empty keys do not share one scope: each call gets a random scope.
func VideoOrderScope(userID, tokenID int, operation, idempotencyKey string) (string, error) {
	generated := false
	if idempotencyKey == "" {
		randomKey, err := common.GenerateRandomCharsKey(32)
		if err != nil {
			return "", err
		}
		idempotencyKey = randomKey
		generated = true
	}
	payload, err := common.Marshal([]any{userID, tokenID, operation, generated, idempotencyKey})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// ClaimVideoOrder returns the existing order for an identical replay or
// creates the quoted order. A reused key with a different request digest is
// rejected before any quota movement.
func ClaimVideoOrder(order *VideoOrder) (*VideoOrder, bool, error) {
	if order == nil ||
		strings.TrimSpace(order.IdempotencyScope) == "" ||
		strings.TrimSpace(order.RequestDigest) == "" ||
		strings.TrimSpace(order.PublicID) == "" {
		return nil, false, errors.New("incomplete video order")
	}
	if order.HoldQuota < 0 || order.CapQuota < 0 || (order.CapQuota > 0 && order.HoldQuota > order.CapQuota) {
		return nil, false, errors.New("invalid video order quota bounds")
	}

	candidate := *order
	candidate.ID = 0
	candidate.Phase = VideoOrderQuoted
	candidate.Revision = 1
	candidate.FinalQuota = nil

	var existing VideoOrder
	inserted := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		// Insert-first avoids SELECT ... FOR UPDATE gap-lock deadlocks on MySQL,
		// 23505 aborts on PostgreSQL, and lost races on SQLite. On MySQL,
		// DoNothing compiles to ON DUPLICATE KEY UPDATE id=id, which ignores
		// Columns and can suppress public_id/task_pk conflicts; checking both
		// candidate.ID and the follow-up scope lookup catches those cases (and
		// CLIENT_FOUND_ROWS=true where RowsAffected may still be 1).
		result := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "idempotency_scope"}},
			DoNothing: true,
		}).Create(&candidate)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 && candidate.ID != 0 {
			inserted = true
			return nil
		}
		if err := tx.Where("idempotency_scope = ?", candidate.IdempotencyScope).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.New("video order unique constraint conflict")
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if inserted {
		return &candidate, true, nil
	}
	if existing.RequestDigest != candidate.RequestDigest {
		return nil, false, errVideoOrderIdempotencyConflict
	}
	return &existing, false, nil
}

var (
	errVideoOrderIdempotencyConflict = errors.New("video order idempotency conflict")
	errVideoOrderEventConflict       = errors.New("video order event conflict")
)

func IsVideoOrderIdempotencyConflict(err error) bool {
	return errors.Is(err, errVideoOrderIdempotencyConflict)
}

func IsVideoOrderEventConflict(err error) bool {
	return errors.Is(err, errVideoOrderEventConflict)
}

// AdvanceVideoOrder moves one order phase exactly once. A repeated event key
// with the same target phase and quota succeeds without mutating the order;
// reusing an event key with different parameters returns a conflict error.
func AdvanceVideoOrder(orderID int64, fromPhase, toPhase, eventKey string, quota int) (bool, error) {
	if orderID <= 0 || fromPhase == "" || toPhase == "" || strings.TrimSpace(eventKey) == "" {
		return false, errors.New("incomplete video order transition")
	}
	if quota < 0 {
		return false, errors.New("video order quota cannot be negative")
	}
	if !slices.Contains(videoOrderTransitions[fromPhase], toPhase) {
		return false, fmt.Errorf("invalid video order transition from %s to %s", fromPhase, toPhase)
	}

	advanced := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var order VideoOrder
		if err := lockForUpdate(tx).First(&order, orderID).Error; err != nil {
			return err
		}

		var existingEvent VideoOrderEvent
		findEvent := tx.Where("order_pk = ? AND event_key = ?", order.ID, eventKey).Limit(1).Find(&existingEvent)
		if findEvent.Error != nil {
			return findEvent.Error
		}
		if findEvent.RowsAffected > 0 {
			if existingEvent.Phase != toPhase || existingEvent.Quota != quota {
				return errVideoOrderEventConflict
			}
			return nil
		}

		if order.Phase != fromPhase {
			return errors.New("video order phase changed")
		}

		event := VideoOrderEvent{OrderPK: order.ID, EventKey: eventKey, Phase: toPhase, Quota: quota}
		insert := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "order_pk"}, {Name: "event_key"}},
			DoNothing: true,
		}).Create(&event)
		if insert.Error != nil {
			return insert.Error
		}
		if insert.RowsAffected != 1 || event.ID == 0 {
			if err := tx.Where("order_pk = ? AND event_key = ?", order.ID, eventKey).First(&existingEvent).Error; err != nil {
				return err
			}
			if existingEvent.Phase != toPhase || existingEvent.Quota != quota {
				return errVideoOrderEventConflict
			}
			return nil
		}

		updates := map[string]any{
			"phase":    toPhase,
			"revision": order.Revision + 1,
		}
		switch toPhase {
		case VideoOrderReady, VideoOrderFailed, VideoOrderRefunded, VideoOrderExpired:
			updates["final_quota"] = quota
		}

		update := tx.Model(&VideoOrder{}).
			Where("id = ? AND phase = ? AND revision = ?", order.ID, fromPhase, order.Revision).
			Updates(updates)
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != 1 {
			return errors.New("video order phase changed")
		}
		advanced = true
		return nil
	})
	return advanced, err
}
