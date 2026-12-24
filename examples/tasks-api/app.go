package main

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// App holds the connections to every dependency.
type App struct {
	db       *pgxpool.Pool
	cache    *redis.Client
	s3       *s3.Client
	bucket   string
	vault    string
	apiToken string
	cacheTTL time.Duration
}

// NewApp connects to Postgres, Redis, S3 and Vault, and fails fast if any of
// them is unreachable, so a broken environment is reported at start-up.
func NewApp(ctx context.Context, cfg Config) (*App, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	token, err := readSecret(ctx, cfg.VaultAddr, cfg.VaultToken, cfg.VaultSecretPath, "api_token")
	if err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}

	db, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := db.Ping(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("postgres: migrating: %w", err)
	}

	cache := redis.NewClient(&redis.Options{Addr: cfg.RedisAddr})
	if err := cache.Ping(ctx).Err(); err != nil {
		db.Close()
		return nil, fmt.Errorf("redis: %w", err)
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.AWSRegion))
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("aws: %w", err)
	}
	s3c := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(cfg.AWSEndpoint)
		o.UsePathStyle = true // LocalStack serves buckets by path
	})
	if _, err := s3c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		db.Close()
		return nil, fmt.Errorf("s3: bucket %q: %w", cfg.Bucket, err)
	}

	return &App{db: db, cache: cache, s3: s3c, bucket: cfg.Bucket, vault: cfg.VaultAddr, apiToken: token, cacheTTL: 5 * time.Minute}, nil
}

func (a *App) Close() {
	a.db.Close()
	_ = a.cache.Close()
}

// health reports the state of each dependency.
func (a *App) health(ctx context.Context) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	status := func(err error) string {
		if err != nil {
			return err.Error()
		}
		return "ok"
	}
	_, s3Err := a.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(a.bucket)})
	return map[string]string{
		"postgres": status(a.db.Ping(ctx)),
		"redis":    status(a.cache.Ping(ctx).Err()),
		"s3":       status(s3Err),
		"vault":    status(vaultHealth(ctx, a.vault)),
	}
}
