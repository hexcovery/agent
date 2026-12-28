package exporter

import (
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/hexcovery/agent/internal/collector"
)

// Adding a signal means a proto message, a collector.Message field, an RPC and a
// batch slot. Forget the slot and nothing breaks loudly: the collector fills the
// field, the exporter walks past it, and the data is gone with no error anywhere
// — which is the kind of absence you find months later by asking why a table is
// empty.
//
// Rather than compare names, this fills one field at a time and asks the slots
// which of them recognizes it. Exactly one must, both ways round: a field no
// slot carries is never sent, and two slots on one field would send it twice.
func TestEveryMessageFieldHasExactlyOneSlot(t *testing.T) {
	slots := (&Exporter{}).buildSlots()

	msgType := reflect.TypeOf(collector.Message{})
	fields := 0
	for i := range msgType.NumField() {
		field := msgType.Field(i)
		if field.Type.Kind() != reflect.Slice {
			continue
		}
		fields++

		// A message carrying this field and nothing else: one zero-value
		// element is enough for carries() to see it.
		msg := &collector.Message{}
		elem := reflect.New(field.Type.Elem().Elem())
		reflect.ValueOf(msg).Elem().Field(i).Set(reflect.Append(
			reflect.MakeSlice(field.Type, 0, 1), elem,
		))

		var carriedBy []string
		for _, slot := range slots {
			if slot.carries(msg) {
				carriedBy = append(carriedBy, slot.name())
			}
		}
		switch len(carriedBy) {
		case 1:
		case 0:
			t.Errorf("collector.Message.%s reaches no batch slot: whatever fills it is silently dropped", field.Name)
		default:
			t.Errorf("collector.Message.%s is carried by %v — it would be exported more than once", field.Name, carriedBy)
		}
	}

	if fields == 0 {
		t.Fatal("no slice fields found on collector.Message — this test stopped looking at anything")
	}
	if len(slots) != fields {
		t.Errorf("%d slots for %d message fields: a slot reads a field that no longer exists", len(slots), fields)
	}
}

// The queue is bounded by bytes: a field sizeOf leaves out would grow it unseen.
func TestSizeOfCountsEveryMessageField(t *testing.T) {
	msgType := reflect.TypeOf(collector.Message{})
	for i := range msgType.NumField() {
		field := msgType.Field(i)
		msg := &collector.Message{}
		elem := reflect.New(field.Type.Elem().Elem())
		elem.Elem().FieldByName("TimestampUnixNano").SetInt(1)
		reflect.ValueOf(msg).Elem().Field(i).Set(reflect.Append(reflect.Zero(field.Type), elem))

		want := int64(proto.Size(elem.Interface().(proto.Message)))
		if got := sizeOf(msg); got != want {
			t.Errorf("sizeOf a message with only %s = %d, want %d", field.Name, got, want)
		}
	}
}
