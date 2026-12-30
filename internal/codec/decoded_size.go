package codec

import (
	"reflect"
	"sync"
)

// allocOverhead approximates size-class rounding and headers per heap
// allocation.
const allocOverhead = 16

// DecodedSize estimates the heap bytes reachable from a decoded message. It
// stops as soon as the estimate exceeds limit and then returns limit, so its
// cost is bounded by what the caller already reserved.
func DecodedSize(msg any, limit int64) int64 {
	w := sizeWalker{limit: limit}
	v := reflect.ValueOf(msg)
	if v.Kind() == reflect.Ptr && !v.IsNil() {
		w.add(int64(v.Type().Elem().Size()) + allocOverhead)
		w.walk(v.Elem())
	}
	return min(w.total, limit)
}

type sizeWalker struct {
	total, limit int64
}

func (w *sizeWalker) add(n int64) { w.total += n }

func (w *sizeWalker) done() bool { return w.total > w.limit }

// walk counts what v points to; v's own bytes are counted by its parent.
func (w *sizeWalker) walk(v reflect.Value) {
	if w.done() || !hasPointers(v.Type()) {
		return
	}
	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		w.add(int64(v.Type().Elem().Size()) + allocOverhead)
		w.walk(v.Elem())
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		w.walk(v.Elem())
	case reflect.Struct:
		for _, i := range pointerFields(v.Type()) {
			w.walk(v.Field(i))
			if w.done() {
				return
			}
		}
	case reflect.Slice:
		if v.Cap() == 0 {
			return
		}
		et := v.Type().Elem()
		w.add(int64(v.Cap())*int64(et.Size()) + allocOverhead)
		if hasPointers(et) {
			for i := 0; i < v.Len() && !w.done(); i++ {
				w.walk(v.Index(i))
			}
		}
	case reflect.String:
		if n := v.Len(); n > 0 {
			w.add(int64(n) + allocOverhead)
		}
	case reflect.Map:
		// Generated protobuf messages here have no maps; count entries
		// coarsely rather than ignoring them.
		w.add(int64(v.Len()) * int64(v.Type().Key().Size()+v.Type().Elem().Size()+allocOverhead))
	case reflect.Array:
		for i := 0; i < v.Len() && !w.done(); i++ {
			w.walk(v.Index(i))
		}
	}
}

var pointerFieldCache sync.Map // reflect.Type -> []int

// pointerFields lists the indexes of t's fields that can reference heap data.
func pointerFields(t reflect.Type) []int {
	if f, ok := pointerFieldCache.Load(t); ok {
		return f.([]int)
	}
	var fields []int
	for i := 0; i < t.NumField(); i++ {
		if hasPointers(t.Field(i).Type) {
			fields = append(fields, i)
		}
	}
	pointerFieldCache.Store(t, fields)
	return fields
}

var hasPointersCache sync.Map // reflect.Type -> bool

func hasPointers(t reflect.Type) bool {
	if p, ok := hasPointersCache.Load(t); ok {
		return p.(bool)
	}
	var p bool
	switch t.Kind() {
	case reflect.Ptr, reflect.Slice, reflect.String, reflect.Map, reflect.Interface, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		p = true
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if hasPointers(t.Field(i).Type) {
				p = true
				break
			}
		}
	case reflect.Array:
		p = t.Len() > 0 && hasPointers(t.Elem())
	}
	hasPointersCache.Store(t, p)
	return p
}
