// Package budget enforces spending limits per API key, member, project or
// any other subject, for a gateway in front of paid APIs.
//
// A request names the [Budget]s it is charged to, such as its key, the
// member who owns the key and the member's project, each with its own
// [Limit]s over rolling or calendar [Window]s. [Tracker.Reserve] holds an
// estimate against all of them at once: either every limit has room and
// all are reserved, or the reservation fails with an [*Exceeded] that
// names the subject, the limit, what was used and when the request would
// fit, for a 429 response with Retry-After. When the request finishes,
// [Hold.Settle] records its actual cost, which may exceed the estimate, or
// [Hold.Release] gives the estimate back.
//
// Reservations are idempotent by request ID, holds that are never settled
// expire, and [Tracker.Spent] and [Tracker.Report] answer how much a
// subject has spent. [PostgresStore] keeps the counters for any number of
// gateway processes; [MemoryStore] keeps them in memory.
package budget
