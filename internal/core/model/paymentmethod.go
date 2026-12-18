package model

// Payment methods an organization can pay with (ADR-027 addendum
// 2026-12-16, the catalog setting billing.payment_methods). The values are
// Concord's names; the Stripe driver maps each to Stripe's payment method
// types.
const (
	// PaymentMethodCard covers cards, Apple Pay, Google Pay and Link.
	PaymentMethodCard = "card"
	// PaymentMethodSEPADebit is SEPA Direct Debit (accounts billed in EUR).
	PaymentMethodSEPADebit = "sepa_debit"
	// PaymentMethodUSBankAccount is ACH Direct Debit (accounts billed in USD).
	PaymentMethodUSBankAccount = "us_bank_account"
	// PaymentMethodBankTransfer is a bank transfer to the customer's own
	// account number.
	PaymentMethodBankTransfer = "bank_transfer"
	// PaymentMethodPayPal is PayPal, where the provider offers it.
	PaymentMethodPayPal = "paypal"
	// PaymentMethodInvoice is an invoice with net terms.
	PaymentMethodInvoice = "invoice"
)

// PaymentMethods lists every payment method in a stable order.
func PaymentMethods() []string {
	return []string{
		PaymentMethodCard, PaymentMethodSEPADebit, PaymentMethodUSBankAccount,
		PaymentMethodBankTransfer, PaymentMethodPayPal, PaymentMethodInvoice,
	}
}

// ValidPaymentMethod reports whether name is a payment method.
func ValidPaymentMethod(name string) bool {
	for _, method := range PaymentMethods() {
		if method == name {
			return true
		}
	}
	return false
}
