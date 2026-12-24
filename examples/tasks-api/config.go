package main

import (
	"fmt"
	"os"
)

// Config is read from the environment. The defaults match the local ports
// `torresmo proxy --auto` opens for the addons in torresmo-env.yaml.
type Config struct {
	ListenAddr      string
	DatabaseURL     string
	RedisAddr       string
	AWSEndpoint     string
	AWSRegion       string
	Bucket          string
	VaultAddr       string
	VaultToken      string
	VaultSecretPath string // KV v2 data path holding api_token
}

func LoadConfig() (Config, error) {
	cfg := Config{
		ListenAddr:      env("LISTEN_ADDR", ":8080"),
		DatabaseURL:     env("DATABASE_URL", "postgres://tasks:tasks@127.0.0.1:5432/tasks?sslmode=disable"),
		RedisAddr:       env("REDIS_ADDR", "127.0.0.1:6379"),
		AWSEndpoint:     env("AWS_ENDPOINT_URL", "http://127.0.0.1:4566"),
		AWSRegion:       env("AWS_REGION", "us-east-1"),
		Bucket:          env("S3_BUCKET", "tasks-attachments"),
		VaultAddr:       env("VAULT_ADDR", "http://127.0.0.1:8200"),
		VaultToken:      env("VAULT_TOKEN", "root"),
		VaultSecretPath: env("VAULT_SECRET_PATH", "secret/data/tasks-api"),
	}
	if cfg.Bucket == "" {
		return cfg, fmt.Errorf("S3_BUCKET must not be empty")
	}
	return cfg, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}
