package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	dlp "cloud.google.com/go/dlp/apiv2"
	"cloud.google.com/go/dlp/apiv2/dlppb"
)

var infoTypeNames = []string{"EMAIL_ADDRESS", "AGE", "FIRST_NAME", "LAST_NAME"}

// PIIRedactor redacts sensitive personal data before persisting conversation text.
type PIIRedactor interface {
	Deidentify(ctx context.Context, item string) (string, error)
}

type dlpRedactor struct {
	projectID string
	client    *dlp.Client
}

func newDLPRedactor(ctx context.Context, projectID string) (*dlpRedactor, error) {
	client, err := dlp.NewClient(ctx)
	if err != nil {
		return nil, err
	}
	return &dlpRedactor{projectID: projectID, client: client}, nil
}

func (d *dlpRedactor) Close() error {
	if d == nil || d.client == nil {
		return nil
	}
	return d.client.Close()
}

func (d *dlpRedactor) Deidentify(ctx context.Context, item string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	infoTypes := make([]*dlppb.InfoType, len(infoTypeNames))
	for i, it := range infoTypeNames {
		infoTypes[i] = &dlppb.InfoType{Name: it}
	}

	req := &dlppb.DeidentifyContentRequest{
		Parent: fmt.Sprintf("projects/%s/locations/global", d.projectID),
		InspectConfig: &dlppb.InspectConfig{
			InfoTypes: infoTypes,
		},
		DeidentifyConfig: &dlppb.DeidentifyConfig{
			Transformation: &dlppb.DeidentifyConfig_InfoTypeTransformations{
				InfoTypeTransformations: &dlppb.InfoTypeTransformations{
					Transformations: []*dlppb.InfoTypeTransformations_InfoTypeTransformation{
						{
							PrimitiveTransformation: &dlppb.PrimitiveTransformation{
								Transformation: &dlppb.PrimitiveTransformation_ReplaceWithInfoTypeConfig{},
							},
						},
					},
				},
			},
		},
		Item: &dlppb.ContentItem{
			DataItem: &dlppb.ContentItem_Value{
				Value: item,
			},
		},
	}

	resp, err := d.client.DeidentifyContent(reqCtx, req)
	if err != nil {
		return "", err
	}
	return resp.GetItem().GetValue(), nil
}

// hashUserID hashes a verified user identifier so Firestore conversation keys avoid storing raw IDs or emails.
func hashUserID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}
