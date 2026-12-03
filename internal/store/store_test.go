package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", "list.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return s, path
}

func TestAddToggleDeleteClear(t *testing.T) {
	s, path := openTemp(t)

	rev, items, err := s.Add([]string{" молоко ", "", "хлеб", "  яйца  десяток "}, 1, "Макс")
	if err != nil {
		t.Fatal(err)
	}
	if rev != 1 || len(items) != 3 {
		t.Fatalf("rev=%d, позиций=%d", rev, len(items))
	}
	if items[2].Text != "яйца десяток" {
		t.Fatalf("пробелы не нормализованы: %q", items[2].Text)
	}

	if _, _, err := s.SetDone(items[1].ID, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Delete(items[0].ID); err != nil {
		t.Fatal(err)
	}
	rev, items, err = s.ClearDone()
	if err != nil {
		t.Fatal(err)
	}
	if rev != 4 || len(items) != 1 || items[0].Text != "яйца десяток" {
		t.Fatalf("после очистки: rev=%d %+v", rev, items)
	}

	// Перечитываем файл — данные должны сохраниться.
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rev2, items2 := s2.List()
	if rev2 != 4 || len(items2) != 1 || items2[0].ID != 3 {
		t.Fatalf("после перечитывания: rev=%d %+v", rev2, items2)
	}
	// Новые id продолжают нумерацию, а не начинаются заново.
	_, items3, _ := s2.Add([]string{"сыр"}, 2, "Анна")
	if items3[len(items3)-1].ID != 4 {
		t.Fatalf("ожидали id=4, получили %d", items3[len(items3)-1].ID)
	}
}

func TestErrorsDoNotChangeState(t *testing.T) {
	s, _ := openTemp(t)
	if _, _, err := s.Add([]string{"  ", ""}, 1, "Макс"); !errors.Is(err, ErrEmpty) {
		t.Fatalf("ожидали ErrEmpty, получили %v", err)
	}
	if _, _, err := s.SetDone(99, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ожидали ErrNotFound, получили %v", err)
	}
	if rev, items := s.List(); rev != 0 || len(items) != 0 {
		t.Fatalf("ошибка не должна менять список: rev=%d %+v", rev, items)
	}
}

func TestLongTextTrimmed(t *testing.T) {
	s, _ := openTemp(t)
	_, items, err := s.Add([]string{strings.Repeat("я", 150)}, 1, "Макс")
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(items[0].Text)); n != MaxTextLen {
		t.Fatalf("ожидали %d символов, получили %d", MaxTextLen, n)
	}
}
