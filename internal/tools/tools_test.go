package tools

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/tsutsumi389/nakamise-mcp/internal/api"
)

// unused は、出店者と運営の画面から行えないので、道具にしない操作。
// APIが増えると下のテストが失敗するので、table.go に足すか、ここに書くかを決める。
var unused = map[string]string{
	"購入画面で、お客さまが使う": `
		catalog.CatalogService/SearchProducts catalog.CatalogService/GetPublicProduct
		analytics.ExperimentService/RecordExperiment
		catalog.ImageTestService/ListRunningImageTests
		catalog.FeatureService/ListPublicFeatures catalog.FeatureService/GetPublicFeature
		search.SearchService/ListRelatedProducts search.SearchService/ListRecommendedProducts search.SearchService/SuggestSearch search.SearchService/RecordSearch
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
	"nakamise.customer.v1.CustomerService": true,                                              // 購入画面
	"nakamise.identity.v1.LoginService":    true, "nakamise.identity.v1.ContactService": true, // 画面のサーバーとサービス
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

// 仕事の頼み方に書いた道具は、その人が使えるものだけにする。
func TestTasksUseKnownTools(t *testing.T) {
	servers, err := New(Admin, "test", api.Caller{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	connect := func(level Level) *mcp.ClientSession {
		client, server := mcp.NewInMemoryTransports()
		if _, err := servers[level].Connect(t.Context(), server, nil); err != nil {
			t.Fatal(err)
		}
		s, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), client, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	s := connect(taskLevel)
	known := map[string]bool{}
	for tool, err := range s.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		known[tool.Name] = true
	}
	tool := regexp.MustCompile(`\b(whoami|(list|get|create|update|publish|unpublish|search|batch)_[a-z_]+)\b`)
	for _, task := range tasks[Admin] {
		res, err := s.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: task.name, Arguments: map[string]string{task.argument: "母の日"}})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Messages[0].Content.(*mcp.TextContent).Text
		if !strings.Contains(text, "希望: 母の日") {
			t.Errorf("%s に希望が入りません", task.name)
		}
		for _, name := range tool.FindAllString(text, -1) {
			if !known[name] {
				t.Errorf("%s: %s は使えない道具です", task.name, name)
			}
		}
	}
	if res, err := connect(Read).ListPrompts(t.Context(), nil); err == nil && len(res.Prompts) > 0 {
		t.Error("見るだけのAIに、変更する仕事が出ています")
	}
}
