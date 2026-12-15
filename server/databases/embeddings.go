package databases

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/firestore"
)

const (
	EmbeddingField      = "embedding"
	ContentField        = "content"
	DistanceResultField = "vector_distance"
	DefaultLimitNN      = 6
)

// GuideDocument represents a chunked classical travel-guide passage stored in Firestore.
type GuideDocument struct {
	Content    string             `firestore:"content"`
	Source     string             `firestore:"source"`
	Work       string             `firestore:"work"`
	Citation   string             `firestore:"citation"`
	ChunkIndex int                `firestore:"chunk_index"`
	Embedding  firestore.Vector32 `firestore:"embedding"`
}

// RetrievedPassage is a single nearest-neighbor match returned from Firestore vector search.
type RetrievedPassage struct {
	ID       string
	Content  string
	Source   string
	Work     string
	Citation string
	Distance float64
}

// SearchPassages performs a cosine-distance KNN search against the given collection's embedding field.
func (s *Store) SearchPassages(ctx context.Context, collectionName string, query []float32, limit int) ([]RetrievedPassage, error) {
	if len(query) == 0 {
		return nil, fmt.Errorf("firestore: query embedding is empty")
	}
	if strings.TrimSpace(collectionName) == "" {
		collectionName = DefaultEmbeddingCollection
	}
	if limit <= 0 {
		limit = DefaultLimitNN
	}

	vectorQuery := s.client.Collection(collectionName).FindNearest(
		EmbeddingField,
		firestore.Vector32(query),
		limit,
		firestore.DistanceMeasureCosine,
		&firestore.FindNearestOptions{
			DistanceResultField: DistanceResultField,
		},
	)
	docs, err := vectorQuery.Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}

	passages := make([]RetrievedPassage, 0, len(docs))
	for _, doc := range docs {
		data := doc.Data()
		content := stringField(data, ContentField)
		if strings.TrimSpace(content) == "" {
			continue
		}
		p := RetrievedPassage{
			ID:       doc.Ref.ID,
			Content:  content,
			Source:   stringField(data, "source"),
			Work:     stringField(data, "work"),
			Citation: stringField(data, "citation"),
			Distance: floatField(data, DistanceResultField),
		}
		passages = append(passages, p)
	}
	return passages, nil
}

// UpsertGuides writes guide documents idempotently using Firestore BulkWriter.
func (s *Store) UpsertGuides(ctx context.Context, collectionName string, docs map[string]GuideDocument) error {
	if strings.TrimSpace(collectionName) == "" {
		collectionName = DefaultEmbeddingCollection
	}
	bw := s.client.BulkWriter(ctx)
	col := s.client.Collection(collectionName)

	jobs := make([]*firestore.BulkWriterJob, 0, len(docs))
	for id, doc := range docs {
		if !IsSafeDocID(id) {
			bw.End()
			return fmt.Errorf("firestore: invalid guide document ID %q", id)
		}
		job, err := bw.Set(col.Doc(id), doc)
		if err != nil {
			bw.End()
			return err
		}
		jobs = append(jobs, job)
	}
	bw.End()

	for _, job := range jobs {
		if _, err := job.Results(); err != nil {
			return err
		}
	}
	return nil
}

// FormatPassagesForPrompt formats retrieved guide chunks with source citations for RAG grounding.
func FormatPassagesForPrompt(passages []RetrievedPassage) string {
	if len(passages) == 0 {
		return ""
	}
	blocks := make([]string, 0, len(passages))
	for _, p := range passages {
		header := formatCitationHeader(p)
		if header != "" {
			blocks = append(blocks, fmt.Sprintf("[%s]\n%s", header, strings.TrimSpace(p.Content)))
		} else {
			blocks = append(blocks, strings.TrimSpace(p.Content))
		}
	}
	return strings.Join(blocks, "\n\n---\n\n")
}

func formatCitationHeader(p RetrievedPassage) string {
	var parts []string
	if p.Source != "" {
		parts = append(parts, p.Source)
	}
	if p.Work != "" {
		parts = append(parts, p.Work)
	}
	if p.Citation != "" {
		parts = append(parts, p.Citation)
	}
	return strings.Join(parts, ", ")
}

func stringField(data map[string]any, key string) string {
	v, ok := data[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func floatField(data map[string]any, key string) float64 {
	v, ok := data[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	default:
		return 0
	}
}
