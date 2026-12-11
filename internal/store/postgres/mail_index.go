package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultSearchLimit    = 10
	maxSearchLimit        = 30
	maxIndexedTextBytes   = 256 * 1024
	sqlStateProgramLimit  = "54000"
	maxTrigramSearchTerms = 16
)

// normalizeSearchLang maps supported language aliases onto PostgreSQL text search configurations.
func normalizeSearchLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "fr", "french":
		return "french"
	case "en", "english":
		return "english"
	case "de", "german":
		return "german"
	default:
		return "simple"
	}
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

var searchStopwords = map[string]bool{
	"with": true, "from": true, "that": true, "this": true, "have": true, "been": true,
	"will": true, "what": true, "when": true, "where": true, "your": true, "about": true,
	"pour": true, "dans": true, "avec": true, "sans": true, "plus": true, "tout": true,
	"tous": true, "cette": true, "vous": true, "nous": true, "elle": true, "sont": true,
	"eine": true, "einer": true, "eines": true, "einem": true, "einen": true, "oder": true,
	"auch": true, "nach": true, "uber": true, "über": true, "fuer": true, "nicht": true,
	"sind": true, "wird": true, "sein": true, "noch": true, "mehr": true, "hier": true,
}

func extractTrigramPatterns(queries []store.MailSearchQuery) []string {
	seen := make(map[string]bool)
	var out []string
	for _, q := range queries {
		fields := strings.FieldsFunc(q.Query, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '@' && r != '.'
		})
		for _, tok := range fields {
			tok = strings.Trim(tok, "-_.")
			if tok == "" {
				continue
			}
			lower := strings.ToLower(tok)
			if searchStopwords[lower] {
				continue
			}
			hasSpecial := strings.ContainsAny(tok, "-_@.") || strings.IndexFunc(tok, unicode.IsDigit) >= 0
			if utf8.RuneCountInString(tok) < 4 && !hasSpecial {
				continue
			}
			if seen[lower] {
				continue
			}
			seen[lower] = true
			out = append(out, "%"+escapeLikePattern(lower)+"%")
			if len(out) >= maxTrigramSearchTerms {
				return out
			}
		}
	}
	return out
}

// SearchIndexedMail implements store.Store using local PostgreSQL full-text search (tsvector with
// unaccent + dual stemming), pg_trgm header/filename matching, and flags array filtering.
func (s *Store) SearchIndexedMail(ctx context.Context, user identity.UserID, filter store.MailSearchFilter) ([]store.MailSearchHit, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(user)
	where := []string{fmt.Sprintf("m.user_id = %s", userArg)}

	// Build combined tsquery across all requested languages.
	var tsParts []string
	headlineCfg := "simple"
	for _, q := range filter.Queries {
		qText := strings.TrimSpace(q.Query)
		if qText == "" {
			continue
		}
		lang := normalizeSearchLang(q.Lang)
		if headlineCfg == "simple" && lang != "simple" {
			headlineCfg = lang
		}
		langArg := addArg(lang)
		qArg := addArg(qText)
		tsParts = append(tsParts,
			fmt.Sprintf("(websearch_to_tsquery(%s::regconfig, unaccent(%s)) || websearch_to_tsquery('simple'::regconfig, unaccent(%s)))",
				langArg, qArg, qArg))
	}

	hasTSQ := len(tsParts) > 0
	tsqExpr := "''::tsquery"
	var headlineCfgArg string
	if hasTSQ {
		tsqExpr = "(" + strings.Join(tsParts, " || ") + ")"
		headlineCfgArg = addArg(headlineCfg)
	}

	trgmPatterns := extractTrigramPatterns(filter.Queries)
	hasTrgm := len(trgmPatterns) > 0
	var trgmArg string
	if hasTrgm {
		trgmArg = addArg(trgmPatterns)
	}

	if hasTSQ {
		tsMatch := fmt.Sprintf(
			"(m.search_tsv @@ %s OR EXISTS (SELECT 1 FROM email_attachments a WHERE a.user_id = m.user_id AND a.message_id = m.id AND a.search_tsv @@ %s))",
			tsqExpr, tsqExpr,
		)
		if hasTrgm {
			trgmMatch := fmt.Sprintf(
				"(m.subject ILIKE ANY(%s) OR unaccent(m.subject) ILIKE ANY(%s) OR m.from_addr ILIKE ANY(%s) OR unaccent(m.from_addr) ILIKE ANY(%s) OR m.to_addrs_text ILIKE ANY(%s) OR unaccent(m.to_addrs_text) ILIKE ANY(%s) OR EXISTS (SELECT 1 FROM email_attachments atrgm WHERE atrgm.user_id = m.user_id AND atrgm.message_id = m.id AND (atrgm.filename ILIKE ANY(%s) OR unaccent(atrgm.filename) ILIKE ANY(%s))))",
				trgmArg, trgmArg, trgmArg, trgmArg, trgmArg, trgmArg, trgmArg, trgmArg,
			)
			where = append(where, "("+tsMatch+" OR "+trgmMatch+")")
		} else {
			where = append(where, tsMatch)
		}
	}

	if acct := strings.TrimSpace(filter.Account); acct != "" {
		where = append(where, fmt.Sprintf("m.account = %s", addArg(acct)))
	}
	if folder := strings.TrimSpace(filter.Folder); folder != "" {
		where = append(where, fmt.Sprintf("m.folder = %s", addArg(folder)))
	}
	if from := strings.TrimSpace(filter.From); from != "" {
		p := "%" + escapeLikePattern(from) + "%"
		pArg := addArg(p)
		where = append(where, fmt.Sprintf("(m.from_addr ILIKE %s OR unaccent(m.from_addr) ILIKE unaccent(%s))", pArg, pArg))
	}
	if to := strings.TrimSpace(filter.To); to != "" {
		p := "%" + escapeLikePattern(to) + "%"
		pArg := addArg(p)
		where = append(where, fmt.Sprintf("(m.to_addrs_text ILIKE %s OR unaccent(m.to_addrs_text) ILIKE unaccent(%s))", pArg, pArg))
	}
	if filter.After != nil {
		where = append(where, fmt.Sprintf("m.sent_at >= %s", addArg(*filter.After)))
	}
	if filter.Before != nil {
		where = append(where, fmt.Sprintf("m.sent_at < %s", addArg(*filter.Before)))
	}
	if filter.HasAttachment != nil {
		if *filter.HasAttachment {
			where = append(where, "EXISTS (SELECT 1 FROM email_attachments ah WHERE ah.user_id = m.user_id AND ah.message_id = m.id)")
		} else {
			where = append(where, "NOT EXISTS (SELECT 1 FROM email_attachments ah WHERE ah.user_id = m.user_id AND ah.message_id = m.id)")
		}
	}
	var filenameArg string
	if fname := strings.TrimSpace(filter.Filename); fname != "" {
		p := "%" + escapeLikePattern(fname) + "%"
		filenameArg = addArg(p)
		where = append(where, fmt.Sprintf("EXISTS (SELECT 1 FROM email_attachments af WHERE af.user_id = m.user_id AND af.message_id = m.id AND (af.filename ILIKE %s OR unaccent(af.filename) ILIKE unaccent(%s)))", filenameArg, filenameArg))
	}
	if len(filter.Labels) > 0 {
		where = append(where, fmt.Sprintf("m.flags @> %s::text[]", addArg(filter.Labels)))
	}

	rankExpr := "0.0::float8"
	bodySnippetExpr := "left(m.body_text, 240)"
	if hasTSQ {
		trgmBonus := "0.0"
		if hasTrgm {
			trgmBonus = fmt.Sprintf(
				"(CASE WHEN m.subject ILIKE ANY(%s) OR unaccent(m.subject) ILIKE ANY(%s) THEN 0.25 ELSE 0.0 END + CASE WHEN EXISTS (SELECT 1 FROM email_attachments ab WHERE ab.user_id = m.user_id AND ab.message_id = m.id AND (ab.filename ILIKE ANY(%s) OR unaccent(ab.filename) ILIKE ANY(%s))) THEN 0.30 ELSE 0.0 END)",
				trgmArg, trgmArg, trgmArg, trgmArg,
			)
		}
		rankExpr = fmt.Sprintf(
			"(ts_rank_cd(m.search_tsv, %s)::float8 + COALESCE((SELECT max(ts_rank_cd(ar.search_tsv, %s)) FROM email_attachments ar WHERE ar.user_id = m.user_id AND ar.message_id = m.id), 0.0)::float8 + %s)",
			tsqExpr, tsqExpr, trgmBonus,
		)
		bodySnippetExpr = fmt.Sprintf(
			`ts_headline(%s::regconfig, m.body_text, %s, 'MaxFragments=2, MaxWords=25, MinWords=6, StartSel="", StopSel=""')`,
			headlineCfgArg, tsqExpr,
		)
	}

	limitArg := addArg(limit)
	querySQL := fmt.Sprintf(`
		SELECT m.id, m.account, m.folder, m.uidvalidity, m.uid, m.message_id, m.from_addr, m.to_addrs, m.cc_addrs,
		       m.subject, m.sent_at, m.flags, %s AS body_snippet, %s AS rank
		FROM email_messages m
		WHERE %s
		ORDER BY rank DESC, m.sent_at DESC, m.id DESC
		LIMIT %s`,
		bodySnippetExpr, rankExpr, strings.Join(where, " AND "), limitArg,
	)

	rows, err := s.pool.Query(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("search indexed mail: %w", err)
	}
	defer rows.Close()

	type rowHit struct {
		msgID int64
		hit   store.MailSearchHit
	}
	var results []rowHit
	var msgIDs []int64
	for rows.Next() {
		var r rowHit
		var uidvalidity, uid int64
		if err := rows.Scan(
			&r.msgID,
			&r.hit.Account,
			&r.hit.Folder,
			&uidvalidity,
			&uid,
			&r.hit.MessageID,
			&r.hit.From,
			&r.hit.To,
			&r.hit.Cc,
			&r.hit.Subject,
			&r.hit.SentAt,
			&r.hit.Flags,
			&r.hit.BodySnippet,
			&r.hit.Rank,
		); err != nil {
			return nil, fmt.Errorf("scan mail search hit: %w", err)
		}
		r.hit.UIDValidity = uint32(uidvalidity)
		r.hit.UID = uint32(uid)
		results = append(results, r)
		msgIDs = append(msgIDs, r.msgID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mail search hits: %w", err)
	}
	if len(results) == 0 {
		return nil, nil
	}

	// Fetch attachments for the matched messages in a single user-scoped query.
	var attArgs []any
	addAttArg := func(v any) string {
		attArgs = append(attArgs, v)
		return fmt.Sprintf("$%d", len(attArgs))
	}
	attUserArg := addAttArg(user)
	attMsgIDsArg := addAttArg(msgIDs)

	var attTSQParts []string
	for _, q := range filter.Queries {
		qText := strings.TrimSpace(q.Query)
		if qText == "" {
			continue
		}
		lang := normalizeSearchLang(q.Lang)
		langArg := addAttArg(lang)
		qArg := addAttArg(qText)
		attTSQParts = append(attTSQParts,
			fmt.Sprintf("(websearch_to_tsquery(%s::regconfig, unaccent(%s)) || websearch_to_tsquery('simple'::regconfig, unaccent(%s)))",
				langArg, qArg, qArg))
	}
	matchedExpr := "false"
	attSnippetExpr := "''"
	var matchChecks []string
	if len(attTSQParts) > 0 {
		attHeadlineArg := addAttArg(headlineCfg)
		attTSQ := "(" + strings.Join(attTSQParts, " || ") + ")"
		matchChecks = append(matchChecks, fmt.Sprintf("a.search_tsv @@ %s", attTSQ))
		attSnippetExpr = fmt.Sprintf(
			`CASE WHEN a.search_tsv @@ %s THEN ts_headline(%s::regconfig, a.extracted_text, %s, 'MaxFragments=2, MaxWords=25, MinWords=6, StartSel="", StopSel=""') ELSE '' END`,
			attTSQ, attHeadlineArg, attTSQ,
		)
	}
	if len(trgmPatterns) > 0 {
		attTrgmArg := addAttArg(trgmPatterns)
		matchChecks = append(matchChecks, fmt.Sprintf("(a.filename ILIKE ANY(%s) OR unaccent(a.filename) ILIKE ANY(%s))", attTrgmArg, attTrgmArg))
	}
	if fname := strings.TrimSpace(filter.Filename); fname != "" {
		attFnameArg := addAttArg("%" + escapeLikePattern(fname) + "%")
		matchChecks = append(matchChecks, fmt.Sprintf("(a.filename ILIKE %s OR unaccent(a.filename) ILIKE unaccent(%s))", attFnameArg, attFnameArg))
	}
	if len(matchChecks) > 0 {
		matchedExpr = "(" + strings.Join(matchChecks, " OR ") + ")"
	}

	attSQL := fmt.Sprintf(`
		SELECT a.message_id, a.part_id, a.filename, a.mime_type, a.size_bytes, a.extraction_status,
		       %s AS matched, %s AS snippet
		FROM email_attachments a
		WHERE a.user_id = %s AND a.message_id = ANY(%s::bigint[])
		ORDER BY a.message_id ASC, a.id ASC`,
		matchedExpr, attSnippetExpr, attUserArg, attMsgIDsArg,
	)
	attRows, err := s.pool.Query(ctx, attSQL, attArgs...)
	if err != nil {
		return nil, fmt.Errorf("fetch matched attachments: %w", err)
	}
	defer attRows.Close()

	byMsg := make(map[int64][]store.MailAttachmentHit, len(results))
	for attRows.Next() {
		var msgID int64
		var att store.MailAttachmentHit
		if err := attRows.Scan(
			&msgID,
			&att.PartID,
			&att.Filename,
			&att.MIMEType,
			&att.SizeBytes,
			&att.ExtractionStatus,
			&att.Matched,
			&att.Snippet,
		); err != nil {
			return nil, fmt.Errorf("scan attachment hit: %w", err)
		}
		byMsg[msgID] = append(byMsg[msgID], att)
	}
	if err := attRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate attachment hits: %w", err)
	}

	hits := make([]store.MailSearchHit, 0, len(results))
	for _, r := range results {
		r.hit.Attachments = byMsg[r.msgID]
		hits = append(hits, r.hit)
	}
	return hits, nil
}

// GetIndexedAttachment implements store.Store.
func (s *Store) GetIndexedAttachment(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32, partID string) (store.IndexedAttachmentRecord, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.IndexedAttachmentRecord{}, err
	}
	var (
		row pgx.Row
		rec store.IndexedAttachmentRecord
		uv  int64
		u   int64
	)
	if uidvalidity != 0 {
		row = s.pool.QueryRow(ctx, `
			SELECT m.account, m.folder, m.uidvalidity, m.uid, m.message_id,
			       a.part_id, a.filename, a.mime_type, a.size_bytes, a.content_sha256,
			       a.extraction_status, a.extracted_text, a.text_truncated
			FROM email_attachments a
			JOIN email_messages m ON m.id = a.message_id AND m.user_id = a.user_id
			WHERE m.user_id = $1 AND a.user_id = $1
			  AND m.account = $2 AND m.folder = $3 AND m.uid = $4 AND a.part_id = $5
			  AND m.uidvalidity = $6`,
			user, account, folder, int64(uid), partID, int64(uidvalidity),
		)
	} else {
		row = s.pool.QueryRow(ctx, `
			SELECT m.account, m.folder, m.uidvalidity, m.uid, m.message_id,
			       a.part_id, a.filename, a.mime_type, a.size_bytes, a.content_sha256,
			       a.extraction_status, a.extracted_text, a.text_truncated
			FROM email_attachments a
			JOIN email_messages m ON m.id = a.message_id AND m.user_id = a.user_id
			WHERE m.user_id = $1 AND a.user_id = $1
			  AND m.account = $2 AND m.folder = $3 AND m.uid = $4 AND a.part_id = $5
			ORDER BY m.indexed_at DESC, m.id DESC
			LIMIT 1`,
			user, account, folder, int64(uid), partID,
		)
	}
	err := row.Scan(
		&rec.Account, &rec.Folder, &uv, &u, &rec.MessageID,
		&rec.PartID, &rec.Filename, &rec.MIMEType, &rec.SizeBytes, &rec.ContentSHA256,
		&rec.ExtractionStatus, &rec.ExtractedText, &rec.TextTruncated,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.IndexedAttachmentRecord{}, store.ErrIndexedEmailNotFound
	}
	if err != nil {
		return store.IndexedAttachmentRecord{}, fmt.Errorf("get indexed attachment: %w", err)
	}
	rec.UIDValidity = uint32(uv)
	rec.UID = uint32(u)
	return rec, nil
}

// GetIndexedMessageAttachmentMeta implements store.Store.
func (s *Store) GetIndexedMessageAttachmentMeta(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32) (store.IndexedMessageMeta, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.IndexedMessageMeta{}, err
	}
	var (
		row   pgx.Row
		msgID int64
		meta  store.IndexedMessageMeta
		uv, u int64
	)
	if uidvalidity != 0 {
		row = s.pool.QueryRow(ctx, `
			SELECT id, account, folder, uidvalidity, uid, message_id, subject
			FROM email_messages
			WHERE user_id = $1 AND account = $2 AND folder = $3 AND uid = $4 AND uidvalidity = $5`,
			user, account, folder, int64(uid), int64(uidvalidity),
		)
	} else {
		row = s.pool.QueryRow(ctx, `
			SELECT id, account, folder, uidvalidity, uid, message_id, subject
			FROM email_messages
			WHERE user_id = $1 AND account = $2 AND folder = $3 AND uid = $4
			ORDER BY indexed_at DESC, id DESC
			LIMIT 1`,
			user, account, folder, int64(uid),
		)
	}
	err := row.Scan(&msgID, &meta.Account, &meta.Folder, &uv, &u, &meta.RFCMessageID, &meta.Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.IndexedMessageMeta{}, store.ErrIndexedEmailNotFound
	}
	if err != nil {
		return store.IndexedMessageMeta{}, fmt.Errorf("get indexed message meta: %w", err)
	}
	meta.UIDValidity = uint32(uv)
	meta.UID = uint32(u)

	attRows, err := s.pool.Query(ctx, `
		SELECT part_id, filename, mime_type, size_bytes, content_sha256, extraction_status, text_truncated
		FROM email_attachments
		WHERE user_id = $1 AND message_id = $2
		ORDER BY id ASC`,
		user, msgID,
	)
	if err != nil {
		return store.IndexedMessageMeta{}, fmt.Errorf("list indexed message attachment meta: %w", err)
	}
	defer attRows.Close()
	for attRows.Next() {
		var a store.IndexedAttachmentMeta
		if err := attRows.Scan(
			&a.PartID, &a.Filename, &a.MIMEType, &a.SizeBytes,
			&a.ContentSHA256, &a.ExtractionStatus, &a.TextTruncated,
		); err != nil {
			return store.IndexedMessageMeta{}, fmt.Errorf("scan indexed message attachment meta: %w", err)
		}
		meta.Attachments = append(meta.Attachments, a)
	}
	if err := attRows.Err(); err != nil {
		return store.IndexedMessageMeta{}, fmt.Errorf("iterate indexed message attachment meta: %w", err)
	}
	return meta, nil
}
