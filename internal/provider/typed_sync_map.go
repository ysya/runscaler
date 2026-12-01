package provider

import "sync"

// typedSyncMap provides typed access to the sync.Map operations used by the
// provider. Its zero value is ready to use; it must not be copied after use.
type typedSyncMap[K comparable, V any] struct {
	values sync.Map
}

func (m *typedSyncMap[K, V]) Store(key K, value V) {
	m.values.Store(key, value)
}

func (m *typedSyncMap[K, V]) Load(key K) (value V, ok bool) {
	raw, ok := m.values.Load(key)
	if ok && raw != nil {
		value = raw.(V)
	}
	return value, ok
}

// Range calls fn for each entry until fn returns false, as sync.Map.Range does.
func (m *typedSyncMap[K, V]) Range(fn func(key K, value V) bool) {
	m.values.Range(func(rawKey, raw any) bool {
		var value V
		if raw != nil {
			value = raw.(V)
		}
		return fn(rawKey.(K), value)
	})
}

// CompareAndDelete deletes key only while it still holds value, so a late
// cleanup cannot remove a newer entry stored under the same key. V must be
// comparable, as sync.Map.CompareAndDelete requires.
func (m *typedSyncMap[K, V]) CompareAndDelete(key K, value V) bool {
	return m.values.CompareAndDelete(key, value)
}

func (m *typedSyncMap[K, V]) LoadAndDelete(key K) (value V, ok bool) {
	raw, ok := m.values.LoadAndDelete(key)
	if ok && raw != nil {
		value = raw.(V)
	}
	return value, ok
}
