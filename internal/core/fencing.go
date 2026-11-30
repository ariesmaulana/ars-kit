package core

// Status mirrors workflow.Status. It is a separate type so core stays free of
// any dependency on the application packages; the two have the same underlying
// string, so a conversion is cheap and explicit.
type Status string

const (
	Waiting    Status = "waiting"
	Processing Status = "processing"
	Done       Status = "done"
	Failed     Status = "failed"
)

// Owns reports whether a write that presents held may modify a row whose
// current fencing token is current.
//
// This is the Go mirror of store.go's ownedWhere clause. An outcome write is
// only legal while the claim is live (processing), never after the step
// advanced to waiting. Accepting waiting here would let one claim write twice
// with the same token.
func Owns(status Status, held, current int) bool {
	return status == Processing && held == current
}
