// Package cascade provides KV-cache locality-aware model cascading middleware
// implementing model.Provider along with break-even cost algebra helpers.
//
// Because prompt-cache prefixes match left-to-right, switching an active long
// thread mid-flight from a warm strong model to a weaker model pays a full cold
// cache write penalty whenever Strong/Weak input pricing is smaller than the
// provider's write/read multiplier ratio (w / r). Router enforces this
// invariant automatically while enabling verifier-gated weak-to-strong cascades
// on isolated or cold short-prefix requests.
package cascade
