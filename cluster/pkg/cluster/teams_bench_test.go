package cluster

import "testing"

// BenchmarkResolveGrant measures the oracle. The request path does not
// call it. The numbers are for the review of the ticket's grant rules.
func BenchmarkResolveGrant(b *testing.B) {
	readers := TeamGrant{Name: "readers", Access: GrantRead, Kinds: []string{"x"}}
	writers := TeamGrant{Name: "writers", Access: GrantWrite, Kinds: []string{"post.decision"}}
	two := []TeamGrant{writers, readers}
	many := make([]TeamGrant, 20)
	for i := range many {
		many[i] = TeamGrant{Name: string(rune('a'+(i%26))) + string(rune('a'+i)), Access: GrantWrite, Kinds: []string{"k"}}
	}

	b.Run("two teams", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got := ResolveGrant(DirectGrant{}, two)
			if got.Access != GrantWrite || len(got.Kinds) != 1 {
				b.Fatalf("%+v", got)
			}
		}
	})

	b.Run("twenty teams", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got := ResolveGrant(DirectGrant{}, many)
			if got.Access != GrantWrite {
				b.Fatalf("%+v", got)
			}
		}
	})
}
