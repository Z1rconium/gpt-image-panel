package snippets

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	snippetsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/snippets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const promptSnippetColumns = "id, title, prompt, favorite, created_at, updated_at"

// Store provides CRUD operations for prompt_snippets.
type Store struct {
	db *db.DB
}

// NewStore creates a prompt snippets Store.
func NewStore(database *db.DB) *Store {
	return &Store{db: database}
}

// likeEscaper escapes SQL LIKE wildcards; package-level so the (immutable)
// Replacer is built once instead of per call.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func likeContainsParam(value string) string {
	return "%" + likeEscaper.Replace(value) + "%"
}

func generateSnippetID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "ps_fallback"
	}
	return "ps_" + base64.URLEncoding.EncodeToString(b[:])
}

func scanSnippet(scanner interface{ Scan(...any) error }) (snippetsschema.PromptSnippet, error) {
	var s snippetsschema.PromptSnippet
	var fav int
	err := scanner.Scan(&s.ID, &s.Title, &s.Prompt, &fav, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return snippetsschema.PromptSnippet{}, err
	}
	s.Favorite = fav != 0
	return s, nil
}

// List returns all prompt snippets matching optional query ordered by favorite DESC, updated_at DESC, rowid DESC.
func (s *Store) List(ctx context.Context, query string) ([]snippetsschema.PromptSnippet, error) {
	normalized := strings.TrimSpace(query)
	out := []snippetsschema.PromptSnippet{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var rows *sql.Rows
		var err error
		if normalized != "" {
			like := likeContainsParam(normalized)
			rows, err = conn.QueryContext(
				ctx,
				`SELECT `+promptSnippetColumns+`
				 FROM prompt_snippets
				 WHERE title COLLATE NOCASE LIKE ? ESCAPE '\'
				    OR prompt COLLATE NOCASE LIKE ? ESCAPE '\'
				 ORDER BY favorite DESC, updated_at DESC, rowid DESC`,
				like, like,
			)
		} else {
			rows, err = conn.QueryContext(
				ctx,
				`SELECT `+promptSnippetColumns+`
				 FROM prompt_snippets
				 ORDER BY favorite DESC, updated_at DESC, rowid DESC`,
			)
		}
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			item, err := scanSnippet(rows)
			if err != nil {
				return err
			}
			out = append(out, item)
		}
		return rows.Err()
	}, db.WithMetricName("list_prompt_snippets"))
	return out, err
}

// Create inserts a new prompt snippet with collision retries.
func (s *Store) Create(ctx context.Context, title, prompt string, favorite bool) (snippetsschema.PromptSnippet, error) {
	now := utils.UTCNow(time.Now().UTC())
	favInt := 0
	if favorite {
		favInt = 1
	}

	var created snippetsschema.PromptSnippet
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var insertedID string
		for attempt := 0; attempt < 5; attempt++ {
			id := generateSnippetID()
			_, err := conn.ExecContext(
				ctx,
				`INSERT INTO prompt_snippets (id, title, prompt, favorite, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				id, title, prompt, favInt, now, now,
			)
			if err == nil {
				insertedID = id
				break
			}
			if !strings.Contains(strings.ToLower(err.Error()), "unique") &&
				!strings.Contains(strings.ToLower(err.Error()), "constraint") {
				return err
			}
		}
		if insertedID == "" {
			return errors.New("failed to generate a unique prompt snippet id")
		}
		row := conn.QueryRowContext(
			ctx,
			`SELECT `+promptSnippetColumns+` FROM prompt_snippets WHERE id = ?`,
			insertedID,
		)
		var err error
		created, err = scanSnippet(row)
		return err
	}, db.WithMetricName("create_prompt_snippet"))
	return created, err
}

// Update modifies title, prompt, and/or favorite on snippetID. Returns (nil, nil) if not found.
func (s *Store) Update(ctx context.Context, snippetID string, title, prompt *string, favorite *bool) (*snippetsschema.PromptSnippet, error) {
	var updated *snippetsschema.PromptSnippet
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(
			ctx,
			`SELECT `+promptSnippetColumns+` FROM prompt_snippets WHERE id = ?`,
			snippetID,
		)
		current, err := scanSnippet(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		var cols []string
		var args []any
		if title != nil {
			cols = append(cols, "title = ?")
			args = append(args, *title)
		}
		if prompt != nil {
			cols = append(cols, "prompt = ?")
			args = append(args, *prompt)
		}
		if favorite != nil {
			favInt := 0
			if *favorite {
				favInt = 1
			}
			cols = append(cols, "favorite = ?")
			args = append(args, favInt)
		}

		if len(cols) == 0 {
			updated = &current
			return nil
		}

		now := utils.UTCNow(time.Now().UTC())
		args = append(args, now, snippetID)
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE prompt_snippets SET `+strings.Join(cols, ", ")+`, updated_at = ? WHERE id = ?`,
			args...,
		); err != nil {
			return err
		}

		row = conn.QueryRowContext(
			ctx,
			`SELECT `+promptSnippetColumns+` FROM prompt_snippets WHERE id = ?`,
			snippetID,
		)
		item, err := scanSnippet(row)
		if err != nil {
			return err
		}
		updated = &item
		return nil
	}, db.WithMetricName("update_prompt_snippet"))
	return updated, err
}

// Delete deletes snippetID and returns whether a row was removed.
func (s *Store) Delete(ctx context.Context, snippetID string) (bool, error) {
	var deleted bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM prompt_snippets WHERE id = ?`, snippetID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		deleted = n > 0
		return nil
	}, db.WithMetricName("delete_prompt_snippet"))
	return deleted, err
}
