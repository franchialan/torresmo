package main

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Task struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title"`
	Done      bool      `json:"done"`
	CreatedAt time.Time `json:"created_at"`
}

var errNotFound = errors.New("not found")

func migrate(ctx context.Context, db *pgxpool.Pool) error {
	_, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS tasks (
		id         BIGSERIAL PRIMARY KEY,
		title      TEXT NOT NULL,
		done       BOOLEAN NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	return err
}

func createTask(ctx context.Context, db *pgxpool.Pool, title string) (Task, error) {
	var t Task
	err := db.QueryRow(ctx,
		`INSERT INTO tasks (title) VALUES ($1) RETURNING id, title, done, created_at`, title,
	).Scan(&t.ID, &t.Title, &t.Done, &t.CreatedAt)
	return t, err
}

func getTask(ctx context.Context, db *pgxpool.Pool, id int64) (Task, error) {
	var t Task
	err := db.QueryRow(ctx,
		`SELECT id, title, done, created_at FROM tasks WHERE id = $1`, id,
	).Scan(&t.ID, &t.Title, &t.Done, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, errNotFound
	}
	return t, err
}

func setDone(ctx context.Context, db *pgxpool.Pool, id int64, done bool) (Task, error) {
	var t Task
	err := db.QueryRow(ctx,
		`UPDATE tasks SET done = $2 WHERE id = $1 RETURNING id, title, done, created_at`, id, done,
	).Scan(&t.ID, &t.Title, &t.Done, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, errNotFound
	}
	return t, err
}
