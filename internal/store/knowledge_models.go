package store

import "time"

const (
	VectorPending = "pending"
	VectorDone    = "done"
	QAExtracted   = "extracted"
	QAKept        = "kept"
	QADiscarded   = "discarded"
	QAApproved    = "approved"
	QARejected    = "rejected"
)

type KnowledgeChunk struct {
	ID              int64   `gorm:"primaryKey;autoIncrement"`
	SourceKey       string  `gorm:"size:191;not null;uniqueIndex:uk_chunks_source"`
	Category        string  `gorm:"size:255;not null"`
	Questions       string  `gorm:"type:text;not null"`
	Answer          string  `gorm:"type:text;not null"`
	SectionPath     *string `gorm:"size:512"`
	ContentType     *string `gorm:"size:32"`
	IsKeyClause     bool    `gorm:"not null;default:false"`
	PrevChunkID     *int64
	NextChunkID     *int64
	VectorID        *string `gorm:"size:64"`
	VectorizeStatus string  `gorm:"size:16;not null;default:pending"`
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func (KnowledgeChunk) TableName() string { return "knowledge_chunks" }

type QAExtraction struct {
	ID               int64   `gorm:"primaryKey;autoIncrement"`
	BatchNo          string  `gorm:"size:64;not null"`
	SourceRef        *string `gorm:"size:255"`
	Question         string  `gorm:"type:text;not null"`
	Answer           string  `gorm:"type:text;not null"`
	Status           string  `gorm:"size:16;not null;default:extracted"`
	KnowledgeChunkID *int64  `gorm:"uniqueIndex:uk_staging_chunk"`
	CreatedAt        time.Time
}

func (QAExtraction) TableName() string { return "qa_extraction_staging" }
