package main

import (
	"context"
	"errors"
	"fmt"

	"registry-backend/db"
	"registry-backend/ent"
	"registry-backend/ent/personalaccesstoken"
	"registry-backend/ent/publisher"
	"registry-backend/ent/schema"
	"registry-backend/mapper"
	registry "registry-backend/services/registry"
)

func bootstrapPublisher(ctx context.Context, client *ent.Client, publisherID string) (string, error) {
	if !mapper.IsValidPublisherID(publisherID) {
		return "", errors.New("invalid publisher ID: use lowercase letters, digits and hyphens, starting with a letter")
	}
	const tokenName = "Selfhosted bootstrap"
	return db.WithTxResult(ctx, client, func(tx *ent.Tx) (string, error) {
		err := tx.Publisher.Create().SetID(publisherID).SetName(publisherID).
			OnConflictColumns(publisher.FieldID).Ignore().Exec(ctx)
		if err != nil {
			return "", fmt.Errorf("create publisher: %w", err)
		}
		publisherRow, err := tx.Publisher.Query().Where(publisher.IDEQ(publisherID)).ForUpdate().Only(ctx)
		if err != nil {
			return "", fmt.Errorf("read publisher: %w", err)
		}
		if publisherRow.Status != schema.PublisherStatusTypeActive {
			return "", errors.New("publisher is not active")
		}
		token, err := publisherRow.QueryPersonalAccessTokens().Where(personalaccesstoken.NameEQ(tokenName)).Only(ctx)
		if ent.IsNotFound(err) {
			svc := &registry.RegistryService{}
			token, err = svc.CreatePersonalAccessToken(ctx, tx.Client(), publisherID, tokenName, "Created by a Registry server operator")
		}
		if err != nil {
			return "", err
		}
		return token.Token, nil
	})
}
