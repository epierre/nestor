package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/store"
)

// RecordToolSeen implements mcp.PinStore. It stores the version of a tool seen on connect and
// returns the approved and seen versions. NewlySeen is set only when the seen version changed, so
// concurrent connects report a new version once.
func (s *Store) RecordToolSeen(ctx context.Context, live store.ToolPin) (store.ToolPinState, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.ToolPinState{}, fmt.Errorf("record tool seen: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Insert the row if it is missing, then lock it, so two connects cannot both see it as new.
	if _, err := tx.Exec(ctx, `
		INSERT INTO mcp_tool_pins (server, tool, seen_description, seen_schema_json, seen_hash)
		VALUES ($1, $2, '', '{}', '')
		ON CONFLICT (server, tool) DO NOTHING`, live.Server, live.Tool); err != nil {
		return store.ToolPinState{}, fmt.Errorf("record tool seen: %w", err)
	}
	var (
		approved          store.ToolPin
		description, hash *string
		schema            []byte
		approvedAt        *time.Time
		previousSeenHash  string
		seenAt            time.Time
	)
	err = tx.QueryRow(ctx, `
		SELECT description, schema_json, hash, approved_at, seen_hash, seen_at FROM mcp_tool_pins
		WHERE server = $1 AND tool = $2 FOR UPDATE`, live.Server, live.Tool).
		Scan(&description, &schema, &hash, &approvedAt, &previousSeenHash, &seenAt)
	if err != nil {
		return store.ToolPinState{}, fmt.Errorf("read tool pin: %w", err)
	}

	state := store.ToolPinState{Seen: live, SeenAt: seenAt, NewlySeen: previousSeenHash != live.Hash}
	if state.NewlySeen {
		if err := tx.QueryRow(ctx, `
			UPDATE mcp_tool_pins
			SET seen_description = $3, seen_schema_json = $4, seen_hash = $5, seen_at = now()
			WHERE server = $1 AND tool = $2
			RETURNING seen_at`,
			live.Server, live.Tool, live.Description, live.SchemaJSON, live.Hash).Scan(&state.SeenAt); err != nil {
			return store.ToolPinState{}, fmt.Errorf("record tool seen: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return store.ToolPinState{}, fmt.Errorf("record tool seen: %w", err)
	}

	if hash != nil {
		approved = store.ToolPin{
			Server: live.Server, Tool: live.Tool, Description: *description,
			SchemaJSON: schema, Hash: *hash, ApprovedAt: *approvedAt,
		}
		state.Approved = &approved
	}
	return state, nil
}

// GetToolPin returns the stored pin state for one (server, tool), or store.ErrToolPinNotFound.
func (s *Store) GetToolPin(ctx context.Context, server, tool string) (store.ToolPinState, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT server, tool, description, schema_json, hash, approved_at,
		       seen_description, seen_schema_json, seen_hash, seen_at
		FROM mcp_tool_pins
		WHERE server = $1 AND tool = $2`, server, tool)
	state, err := scanToolPinState(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ToolPinState{}, store.ErrToolPinNotFound
	}
	if err != nil {
		return store.ToolPinState{}, fmt.Errorf("get tool pin: %w", err)
	}
	return state, nil
}

// ListToolPins returns stored pin states ordered by server and tool, optionally filtered to server.
func (s *Store) ListToolPins(ctx context.Context, server string) ([]store.ToolPinState, error) {
	const base = `
		SELECT server, tool, description, schema_json, hash, approved_at,
		       seen_description, seen_schema_json, seen_hash, seen_at
		FROM mcp_tool_pins`
	var (
		rows pgx.Rows
		err  error
	)
	if server == "" {
		rows, err = s.pool.Query(ctx, base+` ORDER BY server ASC, tool ASC`)
	} else {
		rows, err = s.pool.Query(ctx, base+` WHERE server = $1 ORDER BY server ASC, tool ASC`, server)
	}
	if err != nil {
		return nil, fmt.Errorf("list tool pins: %w", err)
	}
	defer rows.Close()

	var out []store.ToolPinState
	for rows.Next() {
		state, err := scanToolPinState(rows)
		if err != nil {
			return nil, fmt.Errorf("list tool pins: %w", err)
		}
		out = append(out, state)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tool pins: %w", err)
	}
	return out, nil
}

func scanToolPinState(row pgx.Row) (store.ToolPinState, error) {
	var (
		server, tool      string
		description, hash *string
		schema            []byte
		approvedAt        *time.Time
		seenDesc          string
		seenSchema        []byte
		seenHash          string
		seenAt            time.Time
	)
	if err := row.Scan(&server, &tool, &description, &schema, &hash, &approvedAt,
		&seenDesc, &seenSchema, &seenHash, &seenAt); err != nil {
		return store.ToolPinState{}, err
	}
	state := store.ToolPinState{
		Seen: store.ToolPin{
			Server:      server,
			Tool:        tool,
			Description: seenDesc,
			SchemaJSON:  seenSchema,
			Hash:        seenHash,
		},
		SeenAt: seenAt,
	}
	if hash != nil {
		approved := store.ToolPin{
			Server:      server,
			Tool:        tool,
			Description: *description,
			SchemaJSON:  schema,
			Hash:        *hash,
			ApprovedAt:  *approvedAt,
		}
		state.Approved = &approved
	}
	return state, nil
}

// ApproveTool approves the version of a tool last seen on connect and returns it. It returns
// store.ErrToolPinNotFound for a tool that has never been seen.
func (s *Store) ApproveTool(ctx context.Context, server, tool string) (store.ToolPin, error) {
	pin := store.ToolPin{Server: server, Tool: tool}
	err := s.pool.QueryRow(ctx, `
		UPDATE mcp_tool_pins
		SET description = seen_description, schema_json = seen_schema_json, hash = seen_hash,
		    approved_at = now()
		WHERE server = $1 AND tool = $2
		RETURNING description, schema_json, hash, approved_at`, server, tool).
		Scan(&pin.Description, &pin.SchemaJSON, &pin.Hash, &pin.ApprovedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ToolPin{}, store.ErrToolPinNotFound
	}
	if err != nil {
		return store.ToolPin{}, fmt.Errorf("approve tool: %w", err)
	}
	return pin, nil
}

// ApproveTools atomically approves all requested tools on server in one transaction, failing with
// store.ErrToolPinNotFound if any row does not exist or store.ErrToolPinChanged if any row's
// seen_hash no longer matches ExpectedSeenHash.
func (s *Store) ApproveTools(ctx context.Context, server string, approvals []store.ToolPinApproval) ([]store.ToolPin, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("approve tools: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	out := make([]store.ToolPin, 0, len(approvals))
	for _, req := range approvals {
		var seenHash string
		err := tx.QueryRow(ctx, `
			SELECT seen_hash FROM mcp_tool_pins
			WHERE server = $1 AND tool = $2 FOR UPDATE`, server, req.Tool).Scan(&seenHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%s__%s: %w", server, req.Tool, store.ErrToolPinNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("lock tool pin %s__%s: %w", server, req.Tool, err)
		}
		if seenHash != req.ExpectedSeenHash {
			return nil, fmt.Errorf("%s__%s: %w", server, req.Tool, store.ErrToolPinChanged)
		}
		pin := store.ToolPin{Server: server, Tool: req.Tool}
		err = tx.QueryRow(ctx, `
			UPDATE mcp_tool_pins
			SET description = seen_description, schema_json = seen_schema_json, hash = seen_hash,
			    approved_at = now()
			WHERE server = $1 AND tool = $2 AND seen_hash = $3
			RETURNING description, schema_json, hash, approved_at`,
			server, req.Tool, req.ExpectedSeenHash).
			Scan(&pin.Description, &pin.SchemaJSON, &pin.Hash, &pin.ApprovedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%s__%s: %w", server, req.Tool, store.ErrToolPinChanged)
		}
		if err != nil {
			return nil, fmt.Errorf("approve tool %s__%s: %w", server, req.Tool, err)
		}
		out = append(out, pin)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("approve tools: %w", err)
	}
	return out, nil
}

// RevokeTools atomically clears approved pin columns for all requested tools on server while
// preserving seen_* columns. It returns a parallel slice reporting whether each tool had an active
// approval prior to revocation, and returns store.ErrToolPinNotFound if any tool has never been
// seen.
func (s *Store) RevokeTools(ctx context.Context, server string, tools []string) ([]bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("revoke tools: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	wasApproved := make([]bool, len(tools))
	for i, tool := range tools {
		err := tx.QueryRow(ctx, `
			SELECT hash IS NOT NULL FROM mcp_tool_pins
			WHERE server = $1 AND tool = $2 FOR UPDATE`, server, tool).Scan(&wasApproved[i])
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%s__%s: %w", server, tool, store.ErrToolPinNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("lock tool pin %s__%s: %w", server, tool, err)
		}
	}

	for i, tool := range tools {
		if !wasApproved[i] {
			continue
		}
		if _, err := tx.Exec(ctx, `
			UPDATE mcp_tool_pins
			SET description = NULL, schema_json = NULL, hash = NULL, approved_at = NULL
			WHERE server = $1 AND tool = $2`, server, tool); err != nil {
			return nil, fmt.Errorf("revoke tool %s__%s: %w", server, tool, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("revoke tools: %w", err)
	}
	return wasApproved, nil
}
