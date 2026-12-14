//go:build unit

package service

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/ent/paymentauditlog"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
)

type paymentConfirmTestProvider struct {
	paymentFulfillmentTestProvider
	err   error
	calls *int
}

type publicEasyPayTestProvider struct {
	paymentOrderLifecycleQueryProvider
}

func (*publicEasyPayTestProvider) SupportedTypes() []payment.PaymentType {
	return []payment.PaymentType{payment.TypeAlipay}
}

func TestReconcilePendingPaymentOrdersPublicEasyPayRequiresVerifiedTrade(t *testing.T) {
	for _, status := range []string{OrderStatusPending, OrderStatusCancelled, OrderStatusExpired} {
		t.Run(status, func(t *testing.T) {
			testPublicEasyPayRecovery(t, status)
		})
	}
}

func testPublicEasyPayRecovery(t *testing.T, status string) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createPaymentFulfillmentSubscriptionOrder(t, ctx, client, status, time.Now())
	order, err := client.PaymentOrder.UpdateOneID(order.ID).
		SetOrderType(payment.OrderTypeBalance).
		ClearPlanID().ClearSubscriptionGroupID().ClearSubscriptionDays().ClearPaidAt().
		SetPaymentTradeNo("").SetAmount(1).SetPayAmount(1).Save(ctx)
	require.NoError(t, err)

	credited := 0.0
	users := &mockUserRepo{getByIDUser: &User{ID: order.UserID}}
	users.updateBalanceFn = func(_ context.Context, _ int64, amount float64) error {
		credited += amount
		return nil
	}
	svc := &PaymentService{
		entClient: client, registry: payment.NewRegistry(), providersLoaded: true, userRepo: users,
		redeemService: NewRedeemService(&paymentFulfillmentRedeemRepo{}, users, nil, &paymentFulfillmentRedeemCacheStub{}, nil, client, nil, nil),
	}
	resp := &payment.QueryOrderResponse{
		Status: payment.ProviderStatusPaid, Amount: 1, TradeNo: "Y123", RequiresTradeNoMatch: true,
	}
	prov := &publicEasyPayTestProvider{paymentOrderLifecycleQueryProvider{key: payment.TypeEasyPay, resp: resp}}
	svc.registry.Register(prov)
	checkUncredited := func() {
		t.Helper()
		count, err := svc.ReconcilePendingPaymentOrders(ctx)
		require.NoError(t, err)
		require.Zero(t, count)
		current, err := client.PaymentOrder.Get(ctx, order.ID)
		require.NoError(t, err)
		require.Equal(t, status, current.Status)
		require.Empty(t, current.PaymentTradeNo)
		require.Zero(t, credited)
	}
	checkUncredited()
	if status == OrderStatusPending {
		require.Equal(t, order.OutTradeNo, prov.lastQueryTradeNo)
	} else {
		require.Zero(t, prov.queryCalls, "do not retry ordinary closed orders")
	}

	// A signed callback reached the service before the gateway adapter was fixed.
	n := &payment.PaymentNotification{OrderID: order.OutTradeNo, TradeNo: "Y123", Amount: 1, Status: payment.NotificationStatusSuccess}
	calls := 0
	failed := paymentConfirmTestProvider{
		paymentFulfillmentTestProvider: paymentFulfillmentTestProvider{key: payment.TypeEasyPay},
		err:                            errors.New("easypay parse query: invalid character '<'"), calls: &calls,
	}
	require.Error(t, svc.ConfirmNotificationUpstream(ctx, failed, n))
	resp.TradeNo = "Y456"
	checkUncredited()
	resp.TradeNo, resp.Amount = "Y123", 2
	checkUncredited()

	resp.Amount = 1
	count, err := svc.ReconcilePendingPaymentOrders(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	current, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, OrderStatusCompleted, current.Status)
	require.Equal(t, n.TradeNo, current.PaymentTradeNo)
	require.Equal(t, 1.0, credited)
	require.NoError(t, svc.HandlePaymentNotification(ctx, n, payment.TypeEasyPay))
	require.Equal(t, 1.0, credited, "a later callback must not credit the order again")
}

func (p paymentConfirmTestProvider) ConfirmNotification(_ context.Context, n *payment.PaymentNotification) error {
	*p.calls++
	if p.err == nil && n.TradeNo == "" {
		n.TradeNo = "upstream-trade"
	}
	return p.err
}

func TestConfirmNotificationUpstreamRecordsAuditOnFailure(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	user, err := client.User.Create().
		SetEmail("confirm-upstream@example.com").
		SetPasswordHash("hash").
		SetUsername("confirm-upstream-user").
		Save(ctx)
	require.NoError(t, err)
	order, err := client.PaymentOrder.Create().
		SetUserID(user.ID).
		SetUserEmail(user.Email).
		SetUserName(user.Username).
		SetAmount(10).
		SetPayAmount(10).
		SetFeeRate(0).
		SetRechargeCode("PAY-CONFIRM-UPSTREAM").
		SetOutTradeNo("sub2_confirm_upstream").
		SetPaymentType(payment.TypeAlipay).
		SetPaymentTradeNo("").
		SetOrderType(payment.OrderTypeBalance).
		SetStatus(OrderStatusPending).
		SetExpiresAt(time.Now().Add(time.Hour)).
		SetClientIP("127.0.0.1").
		SetSrcHost("api.example.com").
		Save(ctx)
	require.NoError(t, err)

	svc := &PaymentService{entClient: client}
	calls := 0
	prov := paymentConfirmTestProvider{
		paymentFulfillmentTestProvider: paymentFulfillmentTestProvider{key: payment.TypeEasyPay},
		err:                            errors.New("easypay confirm: upstream reports order sub2_confirm_upstream as not paid"),
		calls:                          &calls,
	}
	n := &payment.PaymentNotification{OrderID: order.OutTradeNo, TradeNo: "T-unconfirmed", Amount: 10, Status: payment.NotificationStatusSuccess}

	err = svc.ConfirmNotificationUpstream(ctx, prov, n)
	require.Error(t, err)
	require.Equal(t, 1, calls)

	count, err := client.PaymentAuditLog.Query().
		Where(paymentauditlog.OrderIDEQ(strconv.FormatInt(order.ID, 10)), paymentauditlog.ActionEQ("PAYMENT_UPSTREAM_UNCONFIRMED")).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	reloaded, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, OrderStatusPending, reloaded.Status)
}

func TestConfirmNotificationUpstreamPassThrough(t *testing.T) {
	svc := &PaymentService{}
	n := &payment.PaymentNotification{OrderID: "sub2_x", Amount: 10, Status: payment.NotificationStatusSuccess}

	// Providers without the confirmer capability keep their existing flow.
	require.NoError(t, svc.ConfirmNotificationUpstream(context.Background(), paymentFulfillmentTestProvider{key: payment.TypeStripe}, n))

	calls := 0
	prov := paymentConfirmTestProvider{paymentFulfillmentTestProvider: paymentFulfillmentTestProvider{key: payment.TypeEasyPay}, calls: &calls}

	// Non-success notifications are never fulfilled, so they are not queried.
	failed := &payment.PaymentNotification{OrderID: "sub2_x", Status: payment.ProviderStatusFailed}
	require.NoError(t, svc.ConfirmNotificationUpstream(context.Background(), prov, failed))
	require.Equal(t, 0, calls)

	require.NoError(t, svc.ConfirmNotificationUpstream(context.Background(), prov, n))
	require.Equal(t, 1, calls)
	require.Equal(t, "upstream-trade", n.TradeNo)
}
