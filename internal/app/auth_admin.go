package app

import (
	"context"
	"encoding/json"

	"golang.org/x/crypto/bcrypt"
)

func (a *App) bootstrapAdmin(name, password string) error {
	hash, e := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if e != nil {
		return e
	}
	ctx := context.Background()
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, `INSERT INTO admin(id,username,password_hash) VALUES(1,?,?)`, name, hash); e != nil {
		return e
	}
	if e = syncAdminUser(ctx, tx, name, hash); e != nil {
		return e
	}
	return tx.Commit()
}

// syncAdminUser projects the single administrator into MoviePilot's user table.
// The admin table stays the credential authority until the auth path is
// switched, but every write also refreshes the MoviePilot row. It accepts a
// transaction so both rows become visible atomically.
func syncAdminUser(ctx context.Context, db execer, name string, hash []byte) error {
	raw, err := json.Marshal(map[string]any{
		"username": name, "password_hash": hash, "is_active": 1, "is_superuser": 1,
		"permissions": map[string]any{}, "settings": map[string]any{},
	})
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, recordInsertSQL("user", recordTableForKind("user")), name, raw, now())
	return err
}
