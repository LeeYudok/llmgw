package store

import "time"

// SkillRelease stores one immutable skill package and its publication state.
type SkillRelease struct {
	ID          int64     `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"not null;uniqueIndex:skill_release_name_version" json:"name"`
	Version     string    `gorm:"not null;uniqueIndex:skill_release_name_version" json:"version"`
	Status      string    `gorm:"not null" json:"status"`
	Digest      string    `gorm:"not null" json:"sha256"`
	Archive     []byte    `gorm:"not null" json:"-"`
	SubmittedBy string    `gorm:"not null" json:"submitted_by"`
	CreatedAt   time.Time `json:"created_at"`
}
