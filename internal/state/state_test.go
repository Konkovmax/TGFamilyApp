package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdatePersistsAndRollsBack(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Update(func(st *State) error {
		st.Items = append(st.Items, Item{ID: st.NewID(), List: ListShop, Text: "milk"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Ошибка в fn не должна ничего менять.
	_, err = s.Update(func(st *State) error {
		st.Items = nil
		return ErrInvalid
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("ожидали ErrInvalid, получили %v", err)
	}
	if n := len(s.Snapshot().Items); n != 1 {
		t.Fatalf("после ошибки позиций %d, ожидали 1", n)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := s2.Snapshot()
	if st.Rev != 1 || len(st.Items) != 1 || st.Items[0].Text != "milk" || st.NextID != 2 {
		t.Fatalf("после перечитывания: %+v", st)
	}
	if len(st.Categories[ListShop]) == 0 {
		t.Fatal("категории по умолчанию не созданы")
	}
}

func TestSnapshotIsImmutable(t *testing.T) {
	s, _ := Open(t.TempDir())
	before := s.Snapshot()
	s.Update(func(st *State) error {
		st.Items = append(st.Items, Item{ID: st.NewID(), Text: "bread"})
		return nil
	})
	if len(before.Items) != 0 {
		t.Fatal("старый снимок изменился")
	}
}

func TestMigrateV1(t *testing.T) {
	dir := t.TempDir()
	v1 := `{"rev":3,"next_id":3,"items":[{"id":1,"text":"молоко","done":false,"added_by":5,"added_name":"Макс","created_at":"2026-12-03T10:00:00Z"},{"id":2,"text":"хлеб","done":true,"added_by":5,"added_name":"Макс","created_at":"2026-12-03T10:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, "list.json"), []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := s.Snapshot()
	if len(st.Items) != 2 || st.Items[0].Text != "молоко" || !st.Items[0].Pending || st.Items[0].List != ListShop || !st.Items[1].Done {
		t.Fatalf("миграция: %+v", st.Items)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatal("state.json не создан")
	}
}

func TestOccurrences(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Lisbon")
	from := time.Date(2026, 12, 3, 12, 0, 0, 0, loc) // четверг
	to := from.AddDate(0, 0, 14)

	weekly := Event{Weekly: true, Weekday: 5, Time: "19:00"} // пятница
	occ := weekly.Occurrences(from, to, loc)
	if len(occ) != 2 || occ[0].Day() != 4 || occ[1].Day() != 11 || occ[0].Hour() != 19 {
		t.Fatalf("еженедельное: %v", occ)
	}

	thursday := Event{Weekly: true, Weekday: 4, Time: "10:00"} // сегодня, но уже прошло
	if occ := thursday.Occurrences(from, to, loc); len(occ) != 2 || occ[0].Day() != 10 {
		t.Fatalf("прошедшее сегодня не должно попасть: %v", occ)
	}

	once := Event{Date: "2026-12-05", Time: "11:30"}
	if occ := once.Occurrences(from, to, loc); len(occ) != 1 || occ[0].Day() != 5 {
		t.Fatalf("разовое: %v", occ)
	}
	if occ := once.Occurrences(to, to.AddDate(0, 0, 7), loc); len(occ) != 0 {
		t.Fatalf("разовое вне диапазона: %v", occ)
	}
}

func TestEventValidate(t *testing.T) {
	e := Event{Weekly: true, Weekday: 5, Time: "19:00", Date: "2026-01-01"}
	if err := e.Validate(); err != nil || e.Date != "" || len(e.Reminders) != 3 || !e.Reminders[0].On || e.Reminders[1].On {
		t.Fatalf("validate: %v %+v", err, e)
	}
	bad := Event{Weekly: false, Date: "завтра", Time: "19:00"}
	if err := bad.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ожидали ErrInvalid, получили %v", err)
	}
}
