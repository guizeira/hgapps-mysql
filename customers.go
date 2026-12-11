package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var errNotFound = errors.New("customer not found")

var plans = []string{"free", "basic", "pro", "enterprise"}

var states = []string{"AC", "AL", "AP", "AM", "BA", "CE", "DF", "ES", "GO", "MA", "MT", "MS", "MG", "PA", "PB", "PR",
	"PE", "PI", "RJ", "RN", "RS", "RO", "RR", "SC", "SP", "SE", "TO"}

type customer struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Email        string     `json:"email"`
	Phone        string     `json:"phone"`
	BirthDate    *time.Time `json:"birth_date,omitempty"`
	City         string     `json:"city"`
	State        string     `json:"state"`
	Plan         string     `json:"plan"`
	Active       bool       `json:"active"`
	Notes        string     `json:"notes"`
	CreatedByPod string     `json:"created_by_pod"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// customerInput is what forms and the JSON API send.
type customerInput struct {
	Name      string `json:"name"`
	Email     string `json:"email"`
	Phone     string `json:"phone"`
	BirthDate string `json:"birth_date"` // YYYY-MM-DD
	City      string `json:"city"`
	State     string `json:"state"`
	Plan      string `json:"plan"`
	Active    bool   `json:"active"`
	Notes     string `json:"notes"`
}

var phoneRe = regexp.MustCompile(`^[0-9 ()+\-]{0,30}$`)

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// validate normalizes the input and returns field errors.
func (in *customerInput) validate() (map[string]string, *time.Time) {
	errs := map[string]string{}
	in.Name = strings.TrimSpace(in.Name)
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	in.Phone = strings.TrimSpace(in.Phone)
	in.City = strings.TrimSpace(in.City)
	in.State = strings.ToUpper(strings.TrimSpace(in.State))
	in.Plan = strings.ToLower(strings.TrimSpace(in.Plan))
	in.Notes = strings.TrimSpace(in.Notes)
	if in.Plan == "" {
		in.Plan = "free"
	}

	if n := utf8.RuneCountInString(in.Name); n < 2 || n > 120 {
		errs["name"] = "Name must have 2 to 120 characters."
	}
	if a, err := mail.ParseAddress(in.Email); err != nil || a.Address != in.Email || len(in.Email) > 190 {
		errs["email"] = "Enter a valid e-mail address."
	}
	if !phoneRe.MatchString(in.Phone) {
		errs["phone"] = "Phone accepts digits, spaces, + ( ) - and up to 30 characters."
	}
	if utf8.RuneCountInString(in.City) > 80 {
		errs["city"] = "City must have up to 80 characters."
	}
	if in.State != "" && !contains(states, in.State) {
		errs["state"] = "Pick a valid state."
	}
	if !contains(plans, in.Plan) {
		errs["plan"] = "Pick a valid plan."
	}
	if utf8.RuneCountInString(in.Notes) > 2000 {
		errs["notes"] = "Notes must have up to 2000 characters."
	}
	var birth *time.Time
	if s := strings.TrimSpace(in.BirthDate); s != "" {
		t, err := time.Parse("2006-01-02", s)
		switch {
		case err != nil:
			errs["birth_date"] = "Use the format YYYY-MM-DD."
		case t.After(time.Now()) || t.Year() < 1900:
			errs["birth_date"] = "Birth date must be between 1900 and today."
		default:
			birth = &t
		}
	}
	return errs, birth
}

func inputFrom(c customer) customerInput {
	in := customerInput{Name: c.Name, Email: c.Email, Phone: c.Phone, City: c.City, State: c.State,
		Plan: c.Plan, Active: c.Active, Notes: c.Notes}
	if c.BirthDate != nil {
		in.BirthDate = c.BirthDate.Format("2006-01-02")
	}
	return in
}

type store struct {
	db  *sql.DB
	pod string
}

const customerCols = "id, name, email, phone, birth_date, city, state, plan, active, COALESCE(notes, ''), created_by_pod, created_at, updated_at"

type scanner interface{ Scan(...any) error }

func scanCustomer(s scanner) (customer, error) {
	var c customer
	var birth sql.NullTime
	err := s.Scan(&c.ID, &c.Name, &c.Email, &c.Phone, &birth, &c.City, &c.State, &c.Plan, &c.Active, &c.Notes,
		&c.CreatedByPod, &c.CreatedAt, &c.UpdatedAt)
	if birth.Valid {
		t := birth.Time
		c.BirthDate = &t
	}
	return c, err
}

type listQuery struct {
	Search  string
	State   string
	Plan    string
	Page    int
	PerPage int
}

type listResult struct {
	Items []customer
	Total int64
	Pages int
}

func (q listQuery) where() (string, []any) {
	var conds []string
	var args []any
	if s := strings.TrimSpace(q.Search); s != "" {
		like := "%" + escapeLike(s) + "%"
		conds = append(conds, "(name LIKE ? OR email LIKE ? OR city LIKE ? OR phone LIKE ?)")
		args = append(args, like, like, like, like)
	}
	if q.State != "" {
		conds = append(conds, "state = ?")
		args = append(args, q.State)
	}
	if q.Plan != "" {
		conds = append(conds, "plan = ?")
		args = append(args, q.Plan)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (st *store) list(ctx context.Context, q listQuery) (listResult, error) {
	var r listResult
	where, args := q.where()
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM customers"+where, args...).Scan(&r.Total); err != nil {
		return r, err
	}
	if q.PerPage <= 0 {
		q.PerPage = 20
	}
	r.Pages = int((r.Total + int64(q.PerPage) - 1) / int64(q.PerPage))
	if q.Page < 1 {
		q.Page = 1
	}
	rows, err := st.db.QueryContext(ctx, "SELECT "+customerCols+" FROM customers"+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(args, q.PerPage, (q.Page-1)*q.PerPage)...)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	r.Items = []customer{}
	for rows.Next() {
		c, err := scanCustomer(rows)
		if err != nil {
			return r, err
		}
		r.Items = append(r.Items, c)
	}
	return r, rows.Err()
}

// each streams every matching customer (CSV export) without loading all in memory.
func (st *store) each(ctx context.Context, q listQuery, fn func(customer) error) error {
	where, args := q.where()
	rows, err := st.db.QueryContext(ctx, "SELECT "+customerCols+" FROM customers"+where+" ORDER BY id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanCustomer(rows)
		if err != nil {
			return err
		}
		if err := fn(c); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (st *store) get(ctx context.Context, id int64) (customer, error) {
	c, err := scanCustomer(st.db.QueryRowContext(ctx, "SELECT "+customerCols+" FROM customers WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, errNotFound
	}
	return c, err
}

func (st *store) create(ctx context.Context, in customerInput, birth *time.Time) (int64, error) {
	res, err := st.db.ExecContext(ctx, `INSERT INTO customers
  (name, email, phone, birth_date, city, state, plan, active, notes, created_by_pod)
  VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Name, in.Email, in.Phone, birth, in.City, in.State, in.Plan, in.Active, in.Notes, st.pod)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (st *store) update(ctx context.Context, id int64, in customerInput, birth *time.Time) error {
	res, err := st.db.ExecContext(ctx, `UPDATE customers SET name = ?, email = ?, phone = ?, birth_date = ?, city = ?,
  state = ?, plan = ?, active = ?, notes = ? WHERE id = ?`,
		in.Name, in.Email, in.Phone, birth, in.City, in.State, in.Plan, in.Active, in.Notes, id)
	if err != nil {
		return err
	}
	// RowsAffected is 0 when nothing changed, so check existence separately.
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := st.get(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (st *store) delete(ctx context.Context, id int64) error {
	res, err := st.db.ExecContext(ctx, "DELETE FROM customers WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

type stats struct {
	Total    int64
	Active   int64
	ByPlan   []kv
	ByState  []kv
	LastHour int64
}

type kv struct {
	Key   string
	Count int64
}

func (st *store) stats(ctx context.Context) (stats, error) {
	var s stats
	err := st.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(active), 0),
  COALESCE(SUM(created_at >= NOW(3) - INTERVAL 1 HOUR), 0) FROM customers`).Scan(&s.Total, &s.Active, &s.LastHour)
	if err != nil {
		return s, err
	}
	if s.ByPlan, err = st.groupCount(ctx, "plan"); err != nil {
		return s, err
	}
	s.ByState, err = st.groupCount(ctx, "state")
	return s, err
}

// groupCount only receives fixed column names from stats(), never user input.
func (st *store) groupCount(ctx context.Context, col string) ([]kv, error) {
	rows, err := st.db.QueryContext(ctx, fmt.Sprintf(
		"SELECT %[1]s, COUNT(*) FROM customers WHERE %[1]s <> '' GROUP BY %[1]s ORDER BY COUNT(*) DESC LIMIT 10", col))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []kv
	for rows.Next() {
		var k kv
		if err := rows.Scan(&k.Key, &k.Count); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

var (
	firstNames = []string{"Ana", "Bruno", "Carla", "Diego", "Eduarda", "Felipe", "Gabriela", "Henrique", "Isabela", "João",
		"Karina", "Lucas", "Mariana", "Nicolas", "Olivia", "Pedro", "Rafaela", "Samuel", "Tatiana", "Vinicius"}
	lastNames = []string{"Silva", "Santos", "Oliveira", "Souza", "Rodrigues", "Ferreira", "Alves", "Pereira", "Lima",
		"Gomes", "Costa", "Ribeiro", "Martins", "Carvalho", "Almeida"}
	cities = map[string][]string{
		"SP": {"São Paulo", "Campinas", "Santos"}, "RJ": {"Rio de Janeiro", "Niterói"}, "MG": {"Belo Horizonte", "Uberlândia"},
		"PR": {"Curitiba", "Londrina"}, "SC": {"Florianópolis", "Joinville"}, "RS": {"Porto Alegre", "Caxias do Sul"},
		"BA": {"Salvador"}, "PE": {"Recife"}, "CE": {"Fortaleza"}, "DF": {"Brasília"},
	}
	seedStates = []string{"SP", "RJ", "MG", "PR", "SC", "RS", "BA", "PE", "CE", "DF"}
)

// seed inserts n fake customers in one transaction and returns the elapsed time.
func (st *store) seed(ctx context.Context, n int) (time.Duration, error) {
	start := time.Now()
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO customers
  (name, email, phone, birth_date, city, state, plan, active, notes, created_by_pod)
  VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	batch := time.Now().UnixMilli()
	for i := 0; i < n; i++ {
		first, last := firstNames[rng.Intn(len(firstNames))], lastNames[rng.Intn(len(lastNames))]
		uf := seedStates[rng.Intn(len(seedStates))]
		city := cities[uf][rng.Intn(len(cities[uf]))]
		email := fmt.Sprintf("%s.%s.%d.%d@example.com", strings.ToLower(asciiFold(first)), strings.ToLower(asciiFold(last)), batch, i)
		birth := time.Date(1950+rng.Intn(55), time.Month(1+rng.Intn(12)), 1+rng.Intn(28), 0, 0, 0, 0, time.UTC)
		phone := fmt.Sprintf("+55 (%02d) 9%04d-%04d", 11+rng.Intn(89), rng.Intn(10000), rng.Intn(10000))
		if _, err := stmt.ExecContext(ctx, first+" "+last, email, phone, birth, city, uf, plans[rng.Intn(len(plans))],
			rng.Intn(10) > 0, "Generated by seed", st.pod); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func asciiFold(s string) string {
	return strings.NewReplacer("ã", "a", "á", "a", "â", "a", "é", "e", "ê", "e", "í", "i", "ó", "o", "ô", "o", "õ", "o", "ú", "u", "ç", "c").Replace(s)
}

// deleteSeeded removes only rows created by the seed.
func (st *store) deleteSeeded(ctx context.Context) (int64, error) {
	res, err := st.db.ExecContext(ctx, "DELETE FROM customers WHERE notes = 'Generated by seed'")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
