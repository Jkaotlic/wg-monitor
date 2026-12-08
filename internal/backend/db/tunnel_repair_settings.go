package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// TunnelRepairSetting -- настройка автопочинки одного VPN-туннеля.
//
// Строки нет -- автопочинка выключена: включение только явное. Пустой Provider
// -- урезанный режим, лесенка умеет только перезапуск.
type TunnelRepairSetting struct {
	UserID   int64
	TunnelID string
	// TunnelName -- имя VPN-туннеля, когда настройку записывали. id туннеля
	// awg-manager может отдать новому туннелю; другое имя под тем же id --
	// настройка чужая. Пусто -- имя не было известно.
	TunnelName    string
	Enabled       bool
	Provider      string // "" | amnezia | hidemyname | awg3
	Option        string
	AllowRelocate bool
	Policy        *wire.AutoRepairPolicy
	// RelocateSpent -- страна, которую автопочинка уже выпустила при смене
	// локации (место в подписке «Amnezia Premium»). Ставится только
	// SpendRelocation; Put её не меняет -- повторное включение отметку не
	// снимает.
	RelocateSpent string
	UpdatedBy     int64
	UpdatedAt     time.Time
}

type TunnelRepairSettingsRepo struct{ d *DB }

func (d *DB) TunnelRepairSettings() *TunnelRepairSettingsRepo {
	return &TunnelRepairSettingsRepo{d: d}
}

// Get возвращает настройку туннеля. Второе значение false -- строки нет, то
// есть автопочинка выключена; это ответ, а не ошибка.
func (r *TunnelRepairSettingsRepo) Get(userID int64, tunnelID string) (TunnelRepairSetting, bool, error) {
	row := r.d.db.QueryRow(
		`SELECT user_id, tunnel_id, tunnel_name, enabled, provider, option, allow_relocate, relocate_spent, updated_by, updated_at, policy_json
		   FROM tunnel_repair_settings WHERE user_id = ? AND tunnel_id = ?`, userID, tunnelID)
	s, err := scanTunnelRepairSetting(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TunnelRepairSetting{}, false, nil
		}
		return TunnelRepairSetting{}, false, fmt.Errorf("tunnel_repair_settings.Get: %w", err)
	}
	return s, true, nil
}

// List возвращает только включённые настройки роутера, по tunnel_id.
func (r *TunnelRepairSettingsRepo) List(userID int64) ([]TunnelRepairSetting, error) {
	rows, err := r.d.db.Query(
		`SELECT user_id, tunnel_id, tunnel_name, enabled, provider, option, allow_relocate, relocate_spent, updated_by, updated_at, policy_json
		   FROM tunnel_repair_settings WHERE user_id = ? AND enabled = 1 ORDER BY tunnel_id`, userID)
	if err != nil {
		return nil, fmt.Errorf("tunnel_repair_settings.List: %w", err)
	}
	defer rows.Close()
	var out []TunnelRepairSetting
	for rows.Next() {
		s, err := scanTunnelRepairSetting(rows)
		if err != nil {
			return nil, fmt.Errorf("tunnel_repair_settings.List scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func scanTunnelRepairSetting(row interface{ Scan(...any) error }) (TunnelRepairSetting, error) {
	var s TunnelRepairSetting
	var policyJSON string
	err := row.Scan(&s.UserID, &s.TunnelID, &s.TunnelName, &s.Enabled, &s.Provider, &s.Option, &s.AllowRelocate, &s.RelocateSpent, &s.UpdatedBy, &s.UpdatedAt, &policyJSON)
	if err == nil && policyJSON != "" {
		err = json.Unmarshal([]byte(policyJSON), &s.Policy)
	}
	return s, err
}

// Put записывает настройку (upsert); UpdatedAt ставится сейчас, в UTC.
// relocate_spent у существующей строки не трогается: отметку ставит только
// SpendRelocation, и снять её включением заново нельзя.
func (r *TunnelRepairSettingsRepo) Put(s TunnelRepairSetting) error {
	if s.TunnelID == "" {
		return errors.New("tunnel_repair_settings: tunnel_id is required")
	}
	var policyJSON []byte
	if s.Policy != nil {
		var err error
		policyJSON, err = json.Marshal(s.Policy)
		if err != nil {
			return err
		}
	}
	_, err := r.d.db.Exec(
		`INSERT INTO tunnel_repair_settings(user_id, tunnel_id, tunnel_name, enabled, provider, option, allow_relocate, relocate_spent, updated_by, updated_at, policy_json)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(user_id, tunnel_id) DO UPDATE SET
		   tunnel_name    = excluded.tunnel_name,
		   enabled        = excluded.enabled,
		   provider       = excluded.provider,
		   option         = excluded.option,
		   allow_relocate = excluded.allow_relocate,
		   policy_json    = CASE WHEN excluded.policy_json='' THEN tunnel_repair_settings.policy_json ELSE excluded.policy_json END,
		   updated_by     = excluded.updated_by,
		   updated_at     = excluded.updated_at`,
		s.UserID, s.TunnelID, s.TunnelName, s.Enabled, s.Provider, s.Option, s.AllowRelocate, s.RelocateSpent, s.UpdatedBy, time.Now().UTC(), string(policyJSON),
	)
	if err != nil {
		return fmt.Errorf("tunnel_repair_settings.Put: %w", err)
	}
	return nil
}

// Delete убирает настройку VPN-туннеля: он удалён, списан заменой или
// настройка оказалась чужой. Строки нет -- не ошибка.
func (r *TunnelRepairSettingsRepo) Delete(userID int64, tunnelID string) error {
	if _, err := r.d.db.Exec(`DELETE FROM tunnel_repair_settings WHERE user_id = ? AND tunnel_id = ?`, userID, tunnelID); err != nil {
		return fmt.Errorf("tunnel_repair_settings.Delete: %w", err)
	}
	return nil
}

// SpendRelocation ставит отметку «новая страна выпущена» (option), если её
// ещё нет. Строки нет или отметка уже стоит -- ошибка: вторую новую страну
// выпускать нельзя, это ещё одно место в подписке.
func (r *TunnelRepairSettingsRepo) SpendRelocation(userID int64, tunnelID, option string) error {
	if option == "" {
		return errors.New("tunnel_repair_settings: option is required")
	}
	res, err := r.d.db.Exec(
		`UPDATE tunnel_repair_settings SET relocate_spent = ?
		  WHERE user_id = ? AND tunnel_id = ? AND relocate_spent = ''`, option, userID, tunnelID)
	if err != nil {
		return fmt.Errorf("tunnel_repair_settings.SpendRelocation: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("tunnel_repair_settings.SpendRelocation: %w", err)
	}
	if n == 0 {
		return errors.New("tunnel_repair_settings: настройки нет или новая страна уже выпускалась")
	}
	return nil
}
