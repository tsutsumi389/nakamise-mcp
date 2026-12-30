package api

import "google.golang.org/protobuf/reflect/protoreflect"

// Hidden は、隠した個人情報の代わりに入れる文。
const Hidden = "（非表示）"

// personal は、お客さまの個人情報を含む型と、隠し方。
var personal = map[protoreflect.FullName]func(protoreflect.Message){
	// 都道府県は、送料や配達の日数を考えるのに使うので残す。
	"nakamise.order.v1.ShippingAddress": func(m protoreflect.Message) {
		hide(m, "recipient_name", "postal_code", "address_line1", "address_line2", "phone_number")
	},
	// 名入れやメッセージの文。用意された中から選んだ答えは残す。
	"nakamise.order.v1.OptionAnswer": func(m protoreflect.Message) {
		if m.Get(m.Descriptor().Fields().ByName("text")).Bool() {
			hide(m, "value")
		}
	},
}

func hide(m protoreflect.Message, names ...protoreflect.Name) {
	for _, n := range names {
		if f := m.Descriptor().Fields().ByName(n); m.Has(f) {
			m.Set(f, protoreflect.ValueOfString(Hidden))
		}
	}
}

// mask は、m とその中のすべての個人情報を隠す。
func mask(m protoreflect.Message) {
	if fn := personal[m.Descriptor().FullName()]; fn != nil {
		fn(m)
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsMap() || f.Message() == nil:
		case f.IsList():
			for i := range v.List().Len() {
				mask(v.List().Get(i).Message())
			}
		default:
			mask(v.Message())
		}
		return true
	})
}
