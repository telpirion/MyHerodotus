package databases

import (
	"context"
	"fmt"
	"os"
	"strings"

	"cloud.google.com/go/firestore"
	"github.com/telpirion/MyHerodotus/generated"
	"google.golang.org/api/iterator"
)

const (
	DefaultDBName              = "myherodotus"
	DefaultCollectionName      = "Herodotus"
	DefaultEmbeddingCollection = "Guides"
	SubCollectionName          = "Conversations"
)

// DBNameFromEnv returns the configured Firestore database ID or DefaultDBName.
func DBNameFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("FIRESTORE_DB")); v != "" {
		return v
	}
	return DefaultDBName
}

// CollectionNameFromEnv returns the configured conversations collection or DefaultCollectionName.
func CollectionNameFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("COLLECTION_NAME")); v != "" {
		return v
	}
	return DefaultCollectionName
}

// EmbeddingCollectionFromEnv returns the configured vector-search collection or DefaultEmbeddingCollection.
func EmbeddingCollectionFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("EMBEDDING_COLLECTION")); v != "" {
		return v
	}
	return DefaultEmbeddingCollection
}

// Store wraps a reusable Firestore client targeting a single database.
type Store struct {
	client *firestore.Client
}

// NewStore connects to the specified Firestore database (or DefaultDBName if empty).
func NewStore(ctx context.Context, projectID, dbName string) (*Store, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, fmt.Errorf("firestore: projectID is required")
	}
	if strings.TrimSpace(dbName) == "" {
		dbName = DefaultDBName
	}
	client, err := firestore.NewClientWithDatabase(ctx, projectID, dbName)
	if err != nil {
		return nil, err
	}
	return &Store{client: client}, nil
}

// Close releases the underlying Firestore client.
func (s *Store) Close() error {
	if s == nil || s.client == nil {
		return nil
	}
	return s.client.Close()
}

// IsSafeDocID validates that a Firestore document ID is a single non-empty path segment.
func IsSafeDocID(id string) bool {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	if strings.HasPrefix(id, "__") && strings.HasSuffix(id, "__") {
		return false
	}
	return !strings.ContainsAny(id, "/\\\x00")
}

// SaveConversation appends a conversation turn under collectionName/{userKey}/Conversations.
func (s *Store) SaveConversation(ctx context.Context, collectionName, userKey string, convo *generated.ConversationBit) (string, error) {
	if !IsSafeDocID(userKey) {
		return "", fmt.Errorf("firestore: invalid user key")
	}
	conversations := s.client.Collection(collectionName).Doc(userKey).Collection(SubCollectionName)
	docRef, _, err := conversations.Add(ctx, convo)
	if err != nil {
		return "", err
	}
	return docRef.ID, nil
}

// UpdateConversation sets the Rating field on an existing conversation turn owned by userKey.
func (s *Store) UpdateConversation(ctx context.Context, collectionName, userKey, documentID, rating string) error {
	if !IsSafeDocID(userKey) || !IsSafeDocID(documentID) {
		return fmt.Errorf("firestore: invalid user key or document ID")
	}
	docRef := s.client.Collection(collectionName).Doc(userKey).Collection(SubCollectionName).Doc(documentID)
	_, err := docRef.Update(ctx, []firestore.Update{
		{Path: "Rating", Value: rating},
	})
	return err
}

// GetRecentConversations returns up to limit most recent turns in chronological order (oldest first).
func (s *Store) GetRecentConversations(ctx context.Context, collectionName, userKey string, limit int) ([]*generated.ConversationBit, error) {
	if !IsSafeDocID(userKey) {
		return nil, fmt.Errorf("firestore: invalid user key")
	}
	if limit <= 0 {
		limit = 10
	}
	iter := s.client.Collection(collectionName).
		Doc(userKey).
		Collection(SubCollectionName).
		OrderBy("Created", firestore.Desc).
		Limit(limit).
		Documents(ctx)
	defer iter.Stop()

	var desc []*generated.ConversationBit
	for {
		doc, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		convo := new(generated.ConversationBit)
		if err := doc.DataTo(convo); err != nil {
			continue
		}
		desc = append(desc, convo)
	}

	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}
	return desc, nil
}
