package world

import (
	"context"
	"fmt"
	"net/url"

	"github.com/iam-mkd/WorldTree/internal/resp"
	"github.com/jackc/pgx/v5"
)

// openSentinel connects to a world's Postgres or Redis for `doctor --prove`.
func openSentinel(ctx context.Context, kind, rawURL string) (Sentinel, error) {
	switch kind {
	case CheckPostgres:
		c, err := pgx.Connect(ctx, rawURL)
		if err != nil {
			return nil, err
		}
		return &pgSentinel{c}, nil
	case CheckRedis:
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, err
		}
		c, err := resp.Dial(ctx, u.Host)
		if err != nil {
			return nil, err
		}
		return &redisSentinel{c}, nil
	}
	return nil, fmt.Errorf("unknown sentinel kind %q", kind)
}

// pgSentinel writes the token as the one row of a table named after it, so another world
// looks only for that table. The table is dropped afterwards.
type pgSentinel struct{ c *pgx.Conn }

func pgTable(token string) string { return pgx.Identifier{"worldtree_doctor_" + token}.Sanitize() }

// Put creates and fills the table in one transaction: if anything fails, nothing is left.
func (p *pgSentinel) Put(ctx context.Context, token string) error {
	return pgx.BeginFunc(ctx, p.c, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "CREATE TABLE "+pgTable(token)+" (token text NOT NULL)"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO "+pgTable(token)+" (token) VALUES ($1)", token)
		return err
	})
}

func (p *pgSentinel) Has(ctx context.Context, token string) (bool, error) {
	var reg *string
	if err := p.c.QueryRow(ctx, "SELECT to_regclass($1)::text", pgTable(token)).Scan(&reg); err != nil {
		return false, err
	}
	if reg == nil {
		return false, nil
	}
	var n int
	err := p.c.QueryRow(ctx, "SELECT count(*) FROM "+pgTable(token)+" WHERE token = $1", token).Scan(&n)
	return n > 0, err
}

func (p *pgSentinel) Drop(ctx context.Context, token string) error {
	_, err := p.c.Exec(ctx, "DROP TABLE IF EXISTS "+pgTable(token))
	return err
}

func (p *pgSentinel) Close() error { return p.c.Close(context.Background()) }

// redisSentinel writes the token under a key that expires after 10 minutes, so a doctor
// killed before cleanup leaves nothing behind for long.
type redisSentinel struct{ c *resp.Conn }

func redisKey(token string) string { return "worldtree:doctor:" + token }

func (r *redisSentinel) Put(ctx context.Context, token string) error {
	v, err := r.c.Do(ctx, "SET", redisKey(token), token, "EX", "600")
	if err == nil && v != "OK" {
		err = fmt.Errorf("SET replied %v", v)
	}
	return err
}

func (r *redisSentinel) Has(ctx context.Context, token string) (bool, error) {
	v, err := r.c.Do(ctx, "GET", redisKey(token))
	return v == token, err
}

func (r *redisSentinel) Drop(ctx context.Context, token string) error {
	_, err := r.c.Do(ctx, "DEL", redisKey(token))
	return err
}

func (r *redisSentinel) Close() error { return r.c.Close() }
