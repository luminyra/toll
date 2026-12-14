package toll

import "github.com/luminyra/errs"

// Errors returned by this package. Compare them with [errors.Is]; returned
// errors wrap them with details such as the input or the model.
var (
	// ErrSyntax reports a decimal string that is not a number.
	ErrSyntax = errs.Sentinel("toll: invalid number")

	// ErrPrecision reports a decimal with more fractional digits than the
	// type holds, such as an amount below one nano-dollar.
	ErrPrecision = errs.Sentinel("toll: too many decimal places")

	// ErrOverflow reports a value or a product outside the int64 range.
	ErrOverflow = errs.Sentinel("toll: value out of range")

	// ErrNegative reports a negative quantity, rate, factor or threshold.
	ErrNegative = errs.Sentinel("toll: negative value")

	// ErrUnknownModel reports a model that a catalog has no price for.
	ErrUnknownModel = errs.Sentinel("toll: no price for model")

	// ErrInvalidCatalog reports catalog entries that conflict or are
	// incomplete, such as two prices for one model from the same time.
	ErrInvalidCatalog = errs.Sentinel("toll: invalid catalog")
)
