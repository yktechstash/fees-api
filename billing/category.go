package billing

// Category is the kind of charge a Line Item is. The list of Categories is fixed
// by this context.
type Category string

const (
	// CategoryWireTransfer is the Category of a Line Item for a wire transfer.
	CategoryWireTransfer Category = "WIRE_TRANSFER"
	// CategoryFXConversion is the Category of a Line Item for a currency conversion.
	CategoryFXConversion Category = "FX_CONVERSION"
	// CategoryCardTransaction is the Category of a Line Item for a card transaction.
	CategoryCardTransaction Category = "CARD_TRANSACTION"
	// CategoryAccountMaintenance is the Category of a Line Item for keeping an account open.
	CategoryAccountMaintenance Category = "ACCOUNT_MAINTENANCE"
)

// Valid reports whether c is one of the fixed Categories.
func (c Category) Valid() bool {
	switch c {
	case CategoryWireTransfer, CategoryFXConversion, CategoryCardTransaction, CategoryAccountMaintenance:
		return true
	default:
		return false
	}
}
