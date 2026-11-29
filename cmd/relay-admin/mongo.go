package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/rajputomsingh/relay/internal/auth"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

func mongoAPIKeyStoreFactory(ctx context.Context) (apiKeyStore, func() error, error) {
	// Match the repository's local configuration convention without loading
	// the full server config (which requires the legacy API key).
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("load .env configuration: %w", err)
	}

	uri := strings.TrimSpace(os.Getenv("MONGODB_URI"))
	if uri == "" {
		return nil, nil, errors.New("MONGODB_URI is required")
	}

	databaseName := strings.TrimSpace(os.Getenv("MONGODB_DATABASE"))
	if databaseName == "" {
		databaseName = defaultMongoDatabase
	}

	client, err := mongo.Connect(
		options.Client().
			ApplyURI(uri).
			SetAppName("relay-admin").
			SetServerSelectionTimeout(5 * time.Second),
	)
	if err != nil {
		return nil, nil, errors.New("initialize MongoDB connection failed; verify MONGODB_URI")
	}

	if err := client.Ping(ctx, readpref.Primary()); err != nil {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
		defer cancel()
		_ = client.Disconnect(disconnectCtx)
		return nil, nil, errors.New("MongoDB connection failed; verify connectivity and credentials")
	}

	collection := client.Database(databaseName).Collection("api_keys")
	_, err = collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "key_hash", Value: 1}},
		Options: options.Index().
			SetUnique(true).
			SetName("uniq_key_hash"),
	})
	if err != nil {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
		defer cancel()
		_ = client.Disconnect(disconnectCtx)
		return nil, nil, fmt.Errorf("ensure API key hash index: %w", err)
	}

	store := auth.NewAPIKeyStore(collection)
	closeStore := func() error {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
		defer cancel()
		return client.Disconnect(disconnectCtx)
	}
	return store, closeStore, nil
}
