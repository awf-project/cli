package main

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned by an ItemStore when the requested item does not exist.
var ErrNotFound = errors.New("item not found")

// Item is the resource managed by the microservice.
type Item struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// CreateItemRequest carries the fields accepted when creating an item.
type CreateItemRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// UpdateItemRequest carries the fields accepted when replacing an item.
type UpdateItemRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// ListItemsParams controls pagination for listing items.
type ListItemsParams struct {
	Limit  int
	Offset int
}

// ItemStore defines the persistence contract for items.
//
// Implementations must translate driver-specific "no rows" errors to ErrNotFound
// so HTTP handlers can produce consistent status codes.
type ItemStore interface {
	Ping(ctx context.Context) error
	Create(ctx context.Context, req CreateItemRequest) (Item, error)
	Get(ctx context.Context, id int64) (Item, error)
	List(ctx context.Context, params ListItemsParams) ([]Item, error)
	Update(ctx context.Context, id int64, req UpdateItemRequest) (Item, error)
	Delete(ctx context.Context, id int64) error
}
