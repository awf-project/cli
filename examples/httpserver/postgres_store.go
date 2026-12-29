package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "github.com/lib/pq" // Register the PostgreSQL driver for database/sql.
)

const (
	createItemsTableSQL = `
CREATE TABLE IF NOT EXISTS items (
	id BIGSERIAL PRIMARY KEY,
	name TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`

	insertItemSQL = `INSERT INTO items (name, description) VALUES ($1, $2)
	RETURNING id, name, description, created_at, updated_at`

	selectItemSQL = `SELECT id, name, description, created_at, updated_at FROM items WHERE id = $1`

	listItemsSQL = `SELECT id, name, description, created_at, updated_at FROM items
	ORDER BY id LIMIT $1 OFFSET $2`

	updateItemSQL = `UPDATE items SET name = $1, description = $2, updated_at = now()
	WHERE id = $3 RETURNING id, name, description, created_at, updated_at`

	deleteItemSQL = `DELETE FROM items WHERE id = $1`
)

// PostgresStore implements ItemStore on top of PostgreSQL using database/sql.
type PostgresStore struct {
	db *sql.DB
}

// NewPostgresStore opens a PostgreSQL connection, verifies it with PingContext,
// and ensures the items table exists before returning the store.
// The caller owns the returned store and must call Close when done.
func NewPostgresStore(ctx context.Context, dsn string) (*PostgresStore, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("postgres DSN must not be empty")
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	store := &PostgresStore{db: db}
	if err := store.Ping(ctx); err != nil {
		return nil, closeWithError(db, fmt.Errorf("ping postgres: %w", err))
	}
	if err := store.Migrate(ctx); err != nil {
		return nil, closeWithError(db, fmt.Errorf("migrate postgres: %w", err))
	}

	return store, nil
}

func closeWithError(db *sql.DB, cause error) error {
	if err := db.Close(); err != nil {
		return errors.Join(cause, fmt.Errorf("close postgres: %w", err))
	}
	return cause
}

// NewPostgresStoreFromDB wraps an existing *sql.DB without taking ownership
// of its lifecycle.
func NewPostgresStoreFromDB(db *sql.DB) (*PostgresStore, error) {
	if db == nil {
		return nil, fmt.Errorf("postgres db must not be nil")
	}
	return &PostgresStore{db: db}, nil
}

// Close releases the underlying connection pool.
func (s *PostgresStore) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close postgres: %w", err)
	}
	return nil
}

// Migrate creates the items table if it does not already exist.
func (s *PostgresStore) Migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, createItemsTableSQL); err != nil {
		return fmt.Errorf("create items table: %w", err)
	}
	return nil
}

// Ping checks that the database is reachable.
func (s *PostgresStore) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	return nil
}

// Create inserts a new item and returns the database-generated fields.
func (s *PostgresStore) Create(ctx context.Context, req CreateItemRequest) (Item, error) {
	row := s.db.QueryRowContext(ctx, insertItemSQL, req.Name, req.Description)
	item, err := scanItem(row)
	if err != nil {
		return Item{}, fmt.Errorf("insert item: %w", err)
	}
	return item, nil
}

// Get loads an item by its ID, returning ErrNotFound when absent.
func (s *PostgresStore) Get(ctx context.Context, id int64) (Item, error) {
	row := s.db.QueryRowContext(ctx, selectItemSQL, id)
	item, err := scanItem(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Item{}, ErrNotFound
		}
		return Item{}, fmt.Errorf("select item %d: %w", id, err)
	}
	return item, nil
}

// List returns a page of items ordered by ascending ID.
func (s *PostgresStore) List(ctx context.Context, params ListItemsParams) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, listItemsSQL, params.Limit, params.Offset)
	if err != nil {
		return nil, fmt.Errorf("list items: %w", err)
	}
	defer rows.Close()

	items := make([]Item, 0)
	for rows.Next() {
		item, scanErr := scanItem(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan item: %w", scanErr)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate items: %w", err)
	}
	return items, nil
}

// Update replaces an item's mutable fields, returning ErrNotFound when absent.
func (s *PostgresStore) Update(ctx context.Context, id int64, req UpdateItemRequest) (Item, error) {
	row := s.db.QueryRowContext(ctx, updateItemSQL, req.Name, req.Description, id)
	item, err := scanItem(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Item{}, ErrNotFound
		}
		return Item{}, fmt.Errorf("update item %d: %w", id, err)
	}
	return item, nil
}

// Delete removes an item, returning ErrNotFound when no row was deleted.
func (s *PostgresStore) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, deleteItemSQL, id)
	if err != nil {
		return fmt.Errorf("delete item %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted rows for item %d: %w", id, err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanItem(row rowScanner) (Item, error) {
	var item Item
	if err := row.Scan(&item.ID, &item.Name, &item.Description, &item.CreatedAt, &item.UpdatedAt); err != nil {
		return Item{}, fmt.Errorf("scan item: %w", err)
	}
	return item, nil
}
