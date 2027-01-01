package httpclient_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/uxname/liteend-go/internal/httpclient"
)

// The part to copy is a small package of its own per service: an interface at
// the consumer, and a type that turns its methods into calls.

// Invoicer is declared by the code that needs invoices, so its tests use a fake.
type Invoicer interface {
	CreateInvoice(ctx context.Context, orderID string, cents int) (string, error)
}

// billing implements Invoicer over the service's API.
type billing struct{ api *httpclient.Client }

// newBilling is wired once, in internal/app; url and key come from config.
func newBilling(url, key string, trusted ...string) (*billing, error) {
	api, err := httpclient.New(httpclient.Config{
		Name:         "billing",
		BaseURL:      url,
		Header:       http.Header{"Authorization": {"Bearer " + key}},
		TrustedHosts: trusted, // only for a service in your own network
	})
	if err != nil {
		return nil, fmt.Errorf("billing client: %w", err)
	}
	return &billing{api: api}, nil
}

var errAlreadyPaid = errors.New("order is already paid")

// CreateInvoice is a write, retried only because it carries an idempotency key
// that the service understands: the same order always gives the same key.
func (b *billing) CreateInvoice(ctx context.Context, orderID string, cents int) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := b.api.Do(ctx, httpclient.Call{
		Method:         http.MethodPost,
		Path:           "/invoices", // no secrets or personal data here: paths are logged
		In:             map[string]any{"order": orderID, "cents": cents},
		Out:            &out,
		IdempotencyKey: "invoice-" + orderID,
	})
	var status *httpclient.StatusError
	if errors.As(err, &status) && status.Code == http.StatusConflict {
		return "", errAlreadyPaid // an expected outcome becomes a domain error
	}
	if err != nil {
		return "", fmt.Errorf("create invoice: %w", err) // already logged by the client
	}
	return out.ID, nil
}

// A test of billing runs a fake service with httptest and trusts its address.
func Example() {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":"inv-for-`+r.Header.Get("Idempotency-Key")+`"}`)
	}))
	defer fake.Close()

	var invoicer Invoicer
	invoicer, err := newBilling(fake.URL, "test-key", "127.0.0.1")
	if err != nil {
		fmt.Println(err)
		return
	}

	fmt.Println(invoicer.CreateInvoice(context.Background(), "42", 1999))
	// Output: inv-for-invoice-42 <nil>
}
