package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const (
	peopleUniqueViolation     = "23505"
	peopleGoogleResourceIndex = "people_user_google_resource"
	defaultPersonSearchLimit  = 20
	maxPersonSearchLimit      = 50
)

const personColumns = `id, user_id, display_name, aliases, COALESCE(google_resource_name, ''), created_at, updated_at`

type personQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func scanPerson(row pgx.Row) (store.Person, error) {
	var p store.Person
	err := row.Scan(
		&p.ID, &p.UserID, &p.DisplayName, &p.Aliases,
		&p.GoogleResourceName, &p.CreatedAt, &p.UpdatedAt,
	)
	if p.Aliases == nil {
		p.Aliases = []string{}
	}
	return p, err
}

func scanPersonNote(row pgx.Row) (store.PersonNote, error) {
	var n store.PersonNote
	err := row.Scan(&n.ID, &n.UserID, &n.PersonID, &n.Body, &n.CreatedAt, &n.DeletedAt)
	return n, err
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func personError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == peopleUniqueViolation && pgErr.ConstraintName == peopleGoogleResourceIndex {
		return store.ErrPersonConflict
	}
	return err
}

func loadPersonDetails(ctx context.Context, q personQuerier, user identity.UserID, p *store.Person) error {
	tagRows, err := q.Query(ctx, `
		SELECT tag FROM person_tags
		WHERE user_id = $1 AND person_id = $2
		ORDER BY tag ASC`, user, p.ID)
	if err != nil {
		return fmt.Errorf("load person tags: %w", err)
	}
	tags, err := pgx.CollectRows(tagRows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("read person tags: %w", err)
	}
	p.Tags = tags

	noteRows, err := q.Query(ctx, `
		SELECT id, user_id, person_id, body, created_at, deleted_at
		FROM person_notes
		WHERE user_id = $1 AND person_id = $2 AND deleted_at IS NULL
		ORDER BY created_at DESC, id DESC`, user, p.ID)
	if err != nil {
		return fmt.Errorf("load person notes: %w", err)
	}
	notes, err := pgx.CollectRows(noteRows, func(row pgx.CollectableRow) (store.PersonNote, error) {
		return scanPersonNote(row)
	})
	if err != nil {
		return fmt.Errorf("read person notes: %w", err)
	}
	p.Notes = notes
	return nil
}

func insertPersonTagsTx(ctx context.Context, tx pgx.Tx, user identity.UserID, personID int64, tags []string) error {
	for _, tag := range tags {
		if _, err := tx.Exec(ctx, `
			INSERT INTO person_tags (user_id, person_id, tag)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, user, personID, tag); err != nil {
			return fmt.Errorf("insert person tag: %w", err)
		}
	}
	return nil
}

// CreatePerson implements store.Store.
func (s *Store) CreatePerson(ctx context.Context, user identity.UserID, person store.Person) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	var created store.Person
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		created, err = scanPerson(tx.QueryRow(ctx, `
			INSERT INTO people (user_id, display_name, aliases, google_resource_name)
			VALUES ($1, $2, $3, NULLIF($4, ''))
			RETURNING `+personColumns,
			user, person.DisplayName, nonNilStrings(person.Aliases), person.GoogleResourceName))
		if err != nil {
			return fmt.Errorf("create person: %w", personError(err))
		}
		if err := insertPersonTagsTx(ctx, tx, user, created.ID, person.Tags); err != nil {
			return err
		}
		for _, n := range person.Notes {
			if _, err := tx.Exec(ctx, `
				INSERT INTO person_notes (user_id, person_id, body)
				VALUES ($1, $2, $3)`, user, created.ID, n.Body); err != nil {
				return fmt.Errorf("insert person note: %w", err)
			}
		}
		return loadPersonDetails(ctx, tx, user, &created)
	})
	if err != nil {
		return store.Person{}, err
	}
	return created, nil
}

// UpdatePerson implements store.Store.
func (s *Store) UpdatePerson(ctx context.Context, user identity.UserID, id int64, upd store.PersonUpdate) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	var updated store.Person
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanPerson(tx.QueryRow(ctx, `
			SELECT `+personColumns+`
			FROM people
			WHERE user_id = $1 AND id = $2
			FOR UPDATE`, user, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrPersonNotFound
		}
		if err != nil {
			return fmt.Errorf("lock person: %w", err)
		}

		displayName := cur.DisplayName
		if upd.DisplayName != nil {
			displayName = *upd.DisplayName
		}
		aliases := cur.Aliases
		if upd.Aliases != nil {
			aliases = nonNilStrings(*upd.Aliases)
		}
		googleResource := cur.GoogleResourceName
		if upd.GoogleResourceName != nil {
			googleResource = *upd.GoogleResourceName
		}

		updated, err = scanPerson(tx.QueryRow(ctx, `
			UPDATE people
			SET display_name = $3,
				aliases = $4,
				google_resource_name = NULLIF($5, ''),
				updated_at = now()
			WHERE user_id = $1 AND id = $2
			RETURNING `+personColumns,
			user, id, displayName, nonNilStrings(aliases), googleResource))
		if err != nil {
			return fmt.Errorf("update person: %w", personError(err))
		}
		if err := insertPersonTagsTx(ctx, tx, user, id, upd.AddTags); err != nil {
			return err
		}
		if upd.AddNote != nil {
			if _, err := tx.Exec(ctx, `
				INSERT INTO person_notes (user_id, person_id, body)
				VALUES ($1, $2, $3)`, user, id, *upd.AddNote); err != nil {
				return fmt.Errorf("insert person note: %w", err)
			}
		}
		return loadPersonDetails(ctx, tx, user, &updated)
	})
	if err != nil {
		return store.Person{}, err
	}
	return updated, nil
}

// GetPerson implements store.Store.
func (s *Store) GetPerson(ctx context.Context, user identity.UserID, id int64) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	p, err := scanPerson(s.pool.QueryRow(ctx, `
		SELECT `+personColumns+`
		FROM people
		WHERE user_id = $1 AND id = $2`, user, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Person{}, store.ErrPersonNotFound
	}
	if err != nil {
		return store.Person{}, fmt.Errorf("get person: %w", err)
	}
	if err := loadPersonDetails(ctx, s.pool, user, &p); err != nil {
		return store.Person{}, err
	}
	return p, nil
}

// GetPersonByGoogleResource implements store.Store.
func (s *Store) GetPersonByGoogleResource(ctx context.Context, user identity.UserID, resourceName string) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	if resourceName == "" {
		return store.Person{}, store.ErrPersonNotFound
	}
	p, err := scanPerson(s.pool.QueryRow(ctx, `
		SELECT `+personColumns+`
		FROM people
		WHERE user_id = $1 AND google_resource_name = $2`, user, resourceName))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Person{}, store.ErrPersonNotFound
	}
	if err != nil {
		return store.Person{}, fmt.Errorf("get person by google resource: %w", err)
	}
	if err := loadPersonDetails(ctx, s.pool, user, &p); err != nil {
		return store.Person{}, err
	}
	return p, nil
}

// SearchPeople implements store.Store.
func (s *Store) SearchPeople(ctx context.Context, user identity.UserID, filter store.PersonFilter) ([]store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultPersonSearchLimit
	}
	if limit > maxPersonSearchLimit {
		limit = maxPersonSearchLimit
	}

	var (
		clauses = []string{"p.user_id = $1"}
		args    = []any{user}
	)
	if filter.Tag != "" {
		args = append(args, filter.Tag)
		clauses = append(clauses, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM person_tags pt
			WHERE pt.user_id = p.user_id AND pt.person_id = p.id AND pt.tag = $%d
		)`, len(args)))
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		args = append(args, "%"+escapeLikePattern(q)+"%")
		n := len(args)
		clauses = append(clauses, fmt.Sprintf(`(
			p.display_name ILIKE $%d ESCAPE '\'
			OR EXISTS (SELECT 1 FROM unnest(p.aliases) AS a WHERE a ILIKE $%d ESCAPE '\')
			OR EXISTS (
				SELECT 1 FROM person_tags pt
				WHERE pt.user_id = p.user_id AND pt.person_id = p.id AND pt.tag ILIKE $%d ESCAPE '\'
			)
			OR EXISTS (
				SELECT 1 FROM person_notes pn
				WHERE pn.user_id = p.user_id AND pn.person_id = p.id AND pn.deleted_at IS NULL AND pn.body ILIKE $%d ESCAPE '\'
			)
		)`, n, n, n, n))
	}
	args = append(args, limit)
	querySQL := `SELECT ` + personColumns + `
		FROM people p
		WHERE ` + strings.Join(clauses, " AND ") + fmt.Sprintf(`
		ORDER BY p.updated_at DESC, p.id ASC
		LIMIT $%d`, len(args))

	rows, err := s.pool.Query(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("search people: %w", err)
	}
	people, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.Person, error) {
		return scanPerson(row)
	})
	if err != nil {
		return nil, fmt.Errorf("read people: %w", err)
	}
	if len(people) == 0 {
		return people, nil
	}
	if err := s.populatePeopleDetails(ctx, user, people); err != nil {
		return nil, err
	}
	return people, nil
}

func (s *Store) populatePeopleDetails(ctx context.Context, user identity.UserID, people []store.Person) error {
	ids := make([]int64, len(people))
	byID := make(map[int64]int, len(people))
	for i := range people {
		ids[i] = people[i].ID
		byID[people[i].ID] = i
	}

	tagRows, err := s.pool.Query(ctx, `
		SELECT person_id, tag
		FROM person_tags
		WHERE user_id = $1 AND person_id = ANY($2)
		ORDER BY person_id, tag ASC`, user, ids)
	if err != nil {
		return fmt.Errorf("load people tags: %w", err)
	}
	defer tagRows.Close()
	for tagRows.Next() {
		var personID int64
		var tag string
		if err := tagRows.Scan(&personID, &tag); err != nil {
			return fmt.Errorf("scan people tag: %w", err)
		}
		if idx, ok := byID[personID]; ok {
			people[idx].Tags = append(people[idx].Tags, tag)
		}
	}
	if err := tagRows.Err(); err != nil {
		return fmt.Errorf("read people tags: %w", err)
	}

	noteRows, err := s.pool.Query(ctx, `
		SELECT id, user_id, person_id, body, created_at, deleted_at
		FROM person_notes
		WHERE user_id = $1 AND person_id = ANY($2) AND deleted_at IS NULL
		ORDER BY person_id, created_at DESC, id DESC`, user, ids)
	if err != nil {
		return fmt.Errorf("load people notes: %w", err)
	}
	defer noteRows.Close()
	for noteRows.Next() {
		n, err := scanPersonNote(noteRows)
		if err != nil {
			return fmt.Errorf("scan people note: %w", err)
		}
		if idx, ok := byID[n.PersonID]; ok {
			people[idx].Notes = append(people[idx].Notes, n)
		}
	}
	if err := noteRows.Err(); err != nil {
		return fmt.Errorf("read people notes: %w", err)
	}
	return nil
}

// ListPersonTags implements store.Store.
func (s *Store) ListPersonTags(ctx context.Context, user identity.UserID) ([]store.TagCount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT tag, COUNT(*)::int
		FROM person_tags
		WHERE user_id = $1
		GROUP BY tag
		ORDER BY COUNT(*) DESC, tag ASC`, user)
	if err != nil {
		return nil, fmt.Errorf("list person tags: %w", err)
	}
	tags, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.TagCount, error) {
		var tc store.TagCount
		err := row.Scan(&tc.Tag, &tc.Count)
		return tc, err
	})
	if err != nil {
		return nil, fmt.Errorf("read person tags: %w", err)
	}
	return tags, nil
}

// UpdatePersonTags implements store.Store.
func (s *Store) UpdatePersonTags(ctx context.Context, user identity.UserID, personID int64, add, remove []string) ([]string, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	var updated []string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var exists int64
		err := tx.QueryRow(ctx, `
			SELECT id FROM people
			WHERE user_id = $1 AND id = $2
			FOR UPDATE`, user, personID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrPersonNotFound
		}
		if err != nil {
			return fmt.Errorf("lock person: %w", err)
		}
		if err := insertPersonTagsTx(ctx, tx, user, personID, add); err != nil {
			return err
		}
		if len(remove) > 0 {
			if _, err := tx.Exec(ctx, `
				DELETE FROM person_tags
				WHERE user_id = $1 AND person_id = $2 AND tag = ANY($3)`,
				user, personID, remove); err != nil {
				return fmt.Errorf("remove person tags: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE people SET updated_at = now()
			WHERE user_id = $1 AND id = $2`, user, personID); err != nil {
			return fmt.Errorf("touch person: %w", err)
		}
		rows, err := tx.Query(ctx, `
			SELECT tag FROM person_tags
			WHERE user_id = $1 AND person_id = $2
			ORDER BY tag ASC`, user, personID)
		if err != nil {
			return fmt.Errorf("load person tags: %w", err)
		}
		updated, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("read person tags: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// AddPersonNote implements store.Store.
func (s *Store) AddPersonNote(ctx context.Context, user identity.UserID, personID int64, body string) (store.PersonNote, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.PersonNote{}, err
	}
	var added store.PersonNote
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var exists int64
		err := tx.QueryRow(ctx, `
			SELECT id FROM people
			WHERE user_id = $1 AND id = $2
			FOR UPDATE`, user, personID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrPersonNotFound
		}
		if err != nil {
			return fmt.Errorf("lock person: %w", err)
		}
		added, err = scanPersonNote(tx.QueryRow(ctx, `
			INSERT INTO person_notes (user_id, person_id, body)
			VALUES ($1, $2, $3)
			RETURNING id, user_id, person_id, body, created_at, deleted_at`,
			user, personID, body))
		if err != nil {
			return fmt.Errorf("add person note: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE people SET updated_at = now()
			WHERE user_id = $1 AND id = $2`, user, personID); err != nil {
			return fmt.Errorf("touch person: %w", err)
		}
		return nil
	})
	if err != nil {
		return store.PersonNote{}, err
	}
	return added, nil
}

// DeletePersonNote implements store.Store.
func (s *Store) DeletePersonNote(ctx context.Context, user identity.UserID, noteID int64) (store.PersonNote, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.PersonNote{}, err
	}
	var removed store.PersonNote
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		removed, err = scanPersonNote(tx.QueryRow(ctx, `
			UPDATE person_notes
			SET deleted_at = now()
			WHERE user_id = $1 AND id = $2 AND deleted_at IS NULL
			RETURNING id, user_id, person_id, body, created_at, deleted_at`,
			user, noteID))
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrPersonNoteNotFound
		}
		if err != nil {
			return fmt.Errorf("delete person note: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE people SET updated_at = now()
			WHERE user_id = $1 AND id = $2`, user, removed.PersonID); err != nil {
			return fmt.Errorf("touch person: %w", err)
		}
		return nil
	})
	if err != nil {
		return store.PersonNote{}, err
	}
	return removed, nil
}

// DeletePerson implements store.Store.
func (s *Store) DeletePerson(ctx context.Context, user identity.UserID, id int64) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM people WHERE user_id = $1 AND id = $2`, user, id)
	if err != nil {
		return fmt.Errorf("delete person: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrPersonNotFound
	}
	return nil
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLikePattern(s string) string {
	return likeEscaper.Replace(s)
}
