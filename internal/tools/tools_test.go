package tools

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/tsutsumi389/nakamise-mcp/internal/api"
)

// unused は、出店者と運営の画面から行えないので、道具にしない操作。
// APIが増えると下のテストが失敗するので、table.go に足すか、ここに書くかを決める。
var unused = map[string]string{
	"購入画面で、お客さまが使う": `
		catalog.CatalogService/SearchProducts catalog.CatalogService/GetPublicProduct
		order.OrderService/GetCart order.OrderService/SetCartItem order.OrderService/PlaceOrder order.OrderService/ResumeOrder
		order.OrderService/GetOrder order.OrderService/ListOrders order.OrderService/CancelSellerOrder order.OrderService/RequestReturn
		promotion.PromotionService/ListAvailableCoupons promotion.PromotionService/GetPoints promotion.PromotionService/ListPointEntries
		seller.SellerService/GetPublicShop
		support.SupportService/StartThread support.SupportService/ReportProduct support.SupportService/PostReview
		support.SupportService/ListReviews support.SupportService/ListMyReviews`,
	"他のサービスだけが使う": `
		catalog.CatalogService/BatchGetSkus fulfillment.FulfillmentService/StopShipment
		inventory.InventoryService/ReserveStock inventory.InventoryService/ConfirmReservation inventory.InventoryService/ReleaseReservation
		payment.PaymentService/AuthorizePayment payment.PaymentService/SyncPayment payment.PaymentService/CapturePayment
		payment.PaymentService/CancelPayment payment.PaymentService/ListMovements
		promotion.PromotionService/QuoteDiscount promotion.PromotionService/HoldDiscount
		promotion.PromotionService/ConfirmDiscount promotion.PromotionService/ReleaseDiscount`,
}

// skipped は、サービスごと道具にしないもの。
var skipped = map[protoreflect.FullName]bool{
	"nakamise.customer.v1.CustomerService": true, "nakamise.search.v1.SearchService": true, // 購入画面
	"nakamise.identity.v1.LoginService": true, "nakamise.identity.v1.ContactService": true, // 画面のサーバーとサービス
	"nakamise.sample.v1.ReservationService": true, "nakamise.sample.v1.ActivityService": true, // 見本
}

func TestEveryAPIIsConsidered(t *testing.T) {
	known := map[string]bool{}
	for _, entries := range catalog {
		for _, e := range entries {
			known[e.method] = true
		}
	}
	for _, list := range unused {
		for name := range strings.FieldsSeq(list) {
			if known[name] {
				t.Errorf("%s は、道具にしない操作にも書かれています", name)
			}
			known[name] = true
		}
	}
	files, err := api.Files()
	if err != nil {
		t.Fatal(err)
	}
	files.RangeFiles(func(f protoreflect.FileDescriptor) bool {
		for i := range f.Services().Len() {
			s := f.Services().Get(i)
			if skipped[s.FullName()] {
				continue
			}
			for j := range s.Methods().Len() {
				name := strings.TrimPrefix(strings.Replace(string(s.FullName()), ".v1.", ".", 1), "nakamise.") + "/" + string(s.Methods().Get(j).Name())
				if !known[name] {
					t.Errorf("%s を道具にするかを決めてください", name)
				}
				delete(known, name)
			}
		}
		return true
	})
	for name := range known {
		t.Errorf("%s が定義にありません", name)
	}
}

func TestLevels(t *testing.T) {
	files, err := api.Files()
	if err != nil {
		t.Fatal(err)
	}
	for kind, entries := range catalog {
		if _, err := New(kind, "test", api.Caller{}, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, e := range entries {
			m, err := find(files, e.method)
			if err != nil {
				t.Fatal(err)
			}
			// 定義が「何も変えない」としたものだけを、見るだけにする。
			safe := m.Options().(*descriptorpb.MethodOptions).GetIdempotencyLevel() == descriptorpb.MethodOptions_NO_SIDE_EFFECTS
			recorded := m.Name() == "SearchOrders" || m.Name() == "InspectOrder" // 見たことを記録するだけ
			if (e.level == Read) != (safe || recorded) {
				t.Errorf("%s: %s の範囲を確かめてください", kind, e.method)
			}
			if strings.Contains(api.Comment(m), "元に戻せない") && e.level != Critical {
				t.Errorf("%s: %s は元に戻せないので Critical にします", kind, e.method)
			}
			tool, err := toolOf(e, m)
			if err != nil {
				t.Fatal(err)
			}
			if seen[tool.Name] {
				t.Errorf("%s: %s が重なっています", kind, tool.Name)
			}
			seen[tool.Name] = true
		}
	}
}

func TestSchema(t *testing.T) {
	files, err := api.Files()
	if err != nil {
		t.Fatal(err)
	}
	m, err := find(files, "order.OrderService/ListShopOrders")
	if err != nil {
		t.Fatal(err)
	}
	s, err := api.Schema(m.Input())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s)
	for _, want := range []string{`"shop_id":{"type":"string"}`, `"SELLER_ORDER_STATUS_CONFIRMED"`, `"additionalProperties":false`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s がありません: %s", want, b)
		}
	}
}
