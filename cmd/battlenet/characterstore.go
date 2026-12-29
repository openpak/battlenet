package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// D2R rosters live in Postgres (BATTLENET_DATABASE_URL), one row per character, so one database
// backup covers them. characters.json is imported once and left in place.

const charSchema = `
CREATE TABLE IF NOT EXISTS d2r_characters (
  id      bigint PRIMARY KEY,
  subject text NOT NULL,            -- battlenet subject; '' = legacy character with no owner yet
  data    jsonb NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE d2r_characters ADD COLUMN IF NOT EXISTS shared_stash_until timestamptz;
ALTER TABLE d2r_characters ADD COLUMN IF NOT EXISTS next_starter_until timestamptz;
CREATE INDEX IF NOT EXISTS d2r_characters_subject ON d2r_characters (subject);
CREATE TABLE IF NOT EXISTS d2r_shared_stash (
 subject text NOT NULL CHECK(subject <> ''),
 mode text NOT NULL,
 version bigint NOT NULL CHECK(version > 0),
 items jsonb NOT NULL,
 PRIMARY KEY(subject, mode)
);
ALTER TABLE d2r_shared_stash ADD COLUMN IF NOT EXISTS gold jsonb NOT NULL DEFAULT '[0,0,0]'::jsonb;
CREATE TABLE IF NOT EXISTS d2r_club_members (
  club_id numeric(20,0) NOT NULL CHECK (club_id BETWEEN 1 AND 18446744073709551615),
  subject text NOT NULL CHECK (subject <> ''),
  PRIMARY KEY (club_id, subject)
);
CREATE INDEX IF NOT EXISTS d2r_club_members_subject ON d2r_club_members (subject);
CREATE TABLE IF NOT EXISTS d2r_char_state (
  key   text PRIMARY KEY,
  value text NOT NULL
);`

// loadCharactersDB fills the in-memory rosters from Postgres, importing the JSON file first on
// the very first start. Call with charMu held.
func loadCharactersDB(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p := rewardsDB.pool
	if _, err := p.Exec(ctx, charSchema); err != nil {
		return fmt.Errorf("character schema: %w", err)
	}
	var done string
	err := p.QueryRow(ctx, `SELECT value FROM d2r_char_state WHERE key = 'json_imported'`).Scan(&done)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if done == "" {
		if blob, rerr := os.ReadFile(path); rerr == nil {
			var st charStore
			if err := json.Unmarshal(blob, &st); err != nil {
				return fmt.Errorf("parsing %s: %w", path, err)
			}
			charRosters, charUnowned, charNext = st.Accounts, st.Characters, st.Next
			if charRosters == nil {
				charRosters = map[string][]d2rCharacter{}
			}
			if charNext == 0 {
				charNext = 1
			}
			sharedTabs = st.Shared
			if err := importCharactersDB(ctx); err != nil {
				return err
			}
			log.Printf("CHARACTERS: imported %d owned and %d unowned character(s) from %s into Postgres", countCharactersLocked(), len(charUnowned), path)
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		} else if _, err := p.Exec(ctx, `INSERT INTO d2r_char_state (key, value) VALUES ('json_imported', 'yes') ON CONFLICT DO NOTHING`); err != nil {
			return err
		}
	}
	charRosters = map[string][]d2rCharacter{}
	charUnowned = nil
	rows, err := p.Query(ctx, `SELECT subject, data FROM d2r_characters ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var subj, raw string
		if err := rows.Scan(&subj, &raw); err != nil {
			return err
		}
		var c d2rCharacter
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return err
		}
		if subj == "" {
			charUnowned = append(charUnowned, c)
		} else {
			charRosters[subj] = append(charRosters[subj], c)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sharedTabs = map[string]map[string]stashData{}
	tabs, err := p.Query(ctx, `SELECT subject,mode,version,items,gold FROM d2r_shared_stash`)
	if err != nil {
		return err
	}
	defer tabs.Close()
	for tabs.Next() {
		var subj, mode, raw string
		var data stashData
		if err := tabs.Scan(&subj, &mode, &data.Version, &raw, &data.Gold); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &data.Items); err != nil {
			return err
		}
		if sharedTabs[subj] == nil {
			sharedTabs[subj] = map[string]stashData{}
		}
		sharedTabs[subj][mode] = data
	}
	if err := tabs.Err(); err != nil {
		return err
	}
	var next string
	charNext = 1
	if err := p.QueryRow(ctx, `SELECT value FROM d2r_char_state WHERE key = 'next_id'`).Scan(&next); err == nil {
		if n, _ := strconv.ParseUint(next, 10, 64); n > 0 {
			charNext = n
		}
	}
	// Unassigned legacy rows also occupy IDs.
	for _, c := range charUnowned {
		if c.ID >= charNext {
			charNext = c.ID + 1
		}
	}
	// next_id never falls below the highest stored id.
	for _, r := range charRosters {
		for _, c := range r {
			if c.ID >= charNext {
				charNext = c.ID + 1
			}
		}
	}
	return nil
}

// Only the one-time file import writes an entire roster. Never clear live rows.
func importCharactersDB(ctx context.Context) error {
	tx, err := rewardsDB.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	ins := func(subj string, c d2rCharacter) error {
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO d2r_characters (id, subject, data) VALUES ($1,$2,$3)`, int64(c.ID), subj, string(raw))
		return err
	}
	for subj, modes := range sharedTabs {
		for mode, data := range modes {
			raw, err := json.Marshal(data.Items)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO d2r_shared_stash(subject,mode,version,items,gold) VALUES ($1,$2,$3,$4,$5)`, subj, mode, data.Version, string(raw), data.Gold); err != nil {
				return err
			}
		}
	}
	for subj, r := range charRosters {
		for _, c := range r {
			if err := ins(subj, c); err != nil {
				return err
			}
		}
	}
	for _, c := range charUnowned {
		if err := ins("", c); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO d2r_char_state (key,value) VALUES ('json_imported','yes') ON CONFLICT DO NOTHING`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO d2r_char_state (key, value) VALUES ('next_id', $1)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, strconv.FormatUint(charNext, 10)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Character creation and the durable ID counter must advance together.
func insertCharacterDB(subject string, c *d2rCharacter) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := rewardsDB.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Consume the operator's one-use trial in the same transaction as
	// the new hero. A failed insert must leave the trial available.
	if subject != "" && c.standardExpansionStart() && !c.StarterReceived && len(c.Items) == 0 &&
		c.Class < uint64(len(classStartingTable)) && os.Getenv("BATTLENET_D2_STARTING_EQUIPMENT") == "trial" {
		tag, err := tx.Exec(ctx, `UPDATE d2r_characters SET next_starter_until=NULL
 WHERE subject=$1 AND data->>'Class'=$2 AND next_starter_until > now()`,
			subject, strconv.FormatUint(c.Class, 10))
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			c.Items = classStartingItems(c.Class)
			c.StarterReceived = true
		}
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO d2r_characters (id, subject, data) VALUES ($1,$2,$3)`, int64(c.ID), subject, string(raw)); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO d2r_char_state (key,value) VALUES ('next_id',$1)
	ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, strconv.FormatUint(c.ID+1, 10)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Checkpoints cannot create characters or transfer ownership. Call with charMu held.
func saveCharacterLocked(subject string, c d2rCharacter) bool {
	if rewardsDB == nil {
		return saveCharactersLocked()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := json.Marshal(c)
	if err == nil {
		tag, execErr := rewardsDB.pool.Exec(ctx, `UPDATE d2r_characters SET data=$3, updated_at=now() WHERE id=$1 AND subject=$2`, int64(c.ID), subject, string(raw))
		if execErr == nil && tag.RowsAffected() == 1 {
			return true
		}
		err = execErr
		if err == nil {
			err = pgx.ErrNoRows
		}
	}
	log.Printf("CHARACTERS: checkpoint id=%d failed: %v", c.ID, err)
	return false
}
