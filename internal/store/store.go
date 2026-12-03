// Package store хранит общий список покупок в одном JSON-файле.
//
// Для семьи из нескольких человек этого достаточно: данных мало, запись редкая.
// Каждое изменение делается на копии, копия пишется на диск (через временный файл
// и rename, чтобы файл не побился при сбое) и только потом становится текущей.
// Когда понадобится больше (несколько списков, история) — заменить на SQLite.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	MaxTextLen = 100 // символов в одной позиции
	MaxItems   = 500 // позиций в списке
)

var (
	ErrNotFound = errors.New("позиция не найдена")
	ErrEmpty    = errors.New("пустой текст")
	ErrTooMany  = errors.New("слишком много позиций в списке")
)

// Item — одна позиция списка покупок.
type Item struct {
	ID        int64      `json:"id"`
	Text      string     `json:"text"`
	Done      bool       `json:"done"`
	AddedBy   int64      `json:"added_by"`
	AddedName string     `json:"added_name"`
	CreatedAt time.Time  `json:"created_at"`
	DoneAt    *time.Time `json:"done_at,omitempty"`
}

// snapshot — то, что лежит в файле. Rev растёт при каждом изменении:
// по нему страница понимает, что список поменялся и его надо перерисовать.
type snapshot struct {
	Rev    int64  `json:"rev"`
	NextID int64  `json:"next_id"`
	Items  []Item `json:"items"`
}

func (s snapshot) clone() snapshot {
	c := s
	c.Items = make([]Item, len(s.Items))
	copy(c.Items, s.Items)
	return c
}

// Store — потокобезопасное хранилище списка.
type Store struct {
	mu   sync.Mutex
	path string
	data snapshot
	now  func() time.Time
}

// Open читает файл, если он есть, иначе начинает с пустого списка.
func Open(path string) (*Store, error) {
	s := &Store{path: path, data: snapshot{NextID: 1}, now: time.Now}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("создать папку для данных: %w", err)
		}
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("прочитать %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &s.data); err != nil {
		return nil, fmt.Errorf("разобрать %s: %w", path, err)
	}
	if s.data.NextID < 1 {
		s.data.NextID = 1
	}
	return s, nil
}

// List возвращает номер версии и копию списка.
func (s *Store) List() (int64, []Item) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.data.clone()
	return c.Rev, c.Items
}

// Add добавляет позиции (пустые строки пропускает).
func (s *Store) Add(texts []string, byID int64, byName string) (int64, []Item, error) {
	return s.mutate(func(d *snapshot) error {
		added := 0
		for _, t := range texts {
			t = normalize(t)
			if t == "" {
				continue
			}
			if len(d.Items) >= MaxItems {
				return ErrTooMany
			}
			d.Items = append(d.Items, Item{
				ID: d.NextID, Text: t, AddedBy: byID, AddedName: byName, CreatedAt: s.now().UTC(),
			})
			d.NextID++
			added++
		}
		if added == 0 {
			return ErrEmpty
		}
		return nil
	})
}

// SetDone отмечает позицию купленной или снимает отметку.
func (s *Store) SetDone(id int64, done bool) (int64, []Item, error) {
	return s.mutate(func(d *snapshot) error {
		for i := range d.Items {
			if d.Items[i].ID != id {
				continue
			}
			d.Items[i].Done = done
			if done {
				t := s.now().UTC()
				d.Items[i].DoneAt = &t
			} else {
				d.Items[i].DoneAt = nil
			}
			return nil
		}
		return ErrNotFound
	})
}

// Delete удаляет позицию.
func (s *Store) Delete(id int64) (int64, []Item, error) {
	return s.mutate(func(d *snapshot) error {
		for i := range d.Items {
			if d.Items[i].ID == id {
				d.Items = append(d.Items[:i], d.Items[i+1:]...)
				return nil
			}
		}
		return ErrNotFound
	})
}

// ClearDone убирает все купленные позиции.
func (s *Store) ClearDone() (int64, []Item, error) {
	return s.mutate(func(d *snapshot) error {
		kept := d.Items[:0]
		for _, it := range d.Items {
			if !it.Done {
				kept = append(kept, it)
			}
		}
		d.Items = kept
		return nil
	})
}

// mutate применяет изменение к копии, сохраняет её и только потом делает текущей.
func (s *Store) mutate(fn func(*snapshot) error) (int64, []Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.data.clone()
	if err := fn(&next); err != nil {
		return 0, nil, err
	}
	next.Rev++
	if err := s.save(next); err != nil {
		return 0, nil, err
	}
	s.data = next
	c := next.clone()
	return c.Rev, c.Items, nil
}

func (s *Store) save(d snapshot) error {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("записать %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("заменить %s: %w", s.path, err)
	}
	return nil
}

// normalize убирает лишние пробелы и обрезает слишком длинный текст.
func normalize(t string) string {
	t = strings.Join(strings.Fields(t), " ")
	if utf8.RuneCountInString(t) > MaxTextLen {
		t = string([]rune(t)[:MaxTextLen])
	}
	return t
}
