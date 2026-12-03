package parser

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func BenchmarkClaudeS3SidecarMatching(b *testing.B) {
	const root = "s3://bucket/laptop/raw/claude"
	for _, count := range []int{10000, 100000} {
		for _, mixed := range []bool{false, true} {
			b.Run(fmt.Sprintf("objects=%d/mixed=%t", count, mixed), func(b *testing.B) {
				objects := make([]S3Object, 0, count)
				for i := 0; len(objects) < count; i++ {
					base := fmt.Sprintf("%s/proj/session-%06d", root, i)
					objects = append(objects, S3Object{URI: base + ".jsonl", Size: 10})
					if mixed && i%5 == 0 && len(objects) < count {
						if i%10 == 0 {
							objects = append(objects, S3Object{URI: base + "/tool-results/out.txt", Size: 2})
						} else if len(objects)+1 < count {
							subagent := base + "/subagents/agent-one"
							objects = append(objects, S3Object{URI: subagent + ".jsonl", Size: 10}, S3Object{URI: subagent + ".meta.json", Size: 2})
						}
					}
				}
				oldList := listS3Objects
				listS3Objects = func(string) ([]S3Object, error) { return objects, nil }
				b.Cleanup(func() { listS3Objects = oldList })
				b.ResetTimer()
				for b.Loop() {
					_ = s3PrefixScan(root, claudeS3Scanner())
				}
			})
		}
	}
}

func linearClaudeSidecars(uri string, all []S3Object) []S3Object {
	var result []S3Object
	for _, root := range claudeS3SidecarRoots(uri) {
		prefix := strings.TrimSuffix(root, "/") + "/"
		for _, object := range all {
			if strings.HasPrefix(object.URI, prefix) {
				result = append(result, object)
			}
		}
	}
	if meta, ok := ClaudeS3SubagentMetaURI(uri); ok {
		for _, object := range all {
			if object.URI == meta {
				result = append(result, object)
				break
			}
		}
	}
	return result
}

func TestClaudeS3SidecarMatcherMatchesLinearScan(t *testing.T) {
	const root = "s3://bucket/laptop/raw/claude"
	paths := []string{
		"proj/abc.jsonl", "proj/abc0.jsonl", "proj/abc.meta.json",
		"proj/abc/tool-results/z", "proj/abc/tool-results/a", "proj/abc/tool-results-old/x", "proj/abc/tool-resultsX",
		"proj/abc/subagents/agent-one.jsonl", "proj/abc/subagents/agent-one.meta.json", "proj/abc/subagents/agent-one.meta.json",
		"proj/abc/subagents/agent-one/tool-results/x", "proj/abc/subagents/workflows/wf/agent-two.jsonl",
		"proj/abc/subagents/workflows/wf/agent-two/tool-results/x", "proj/abc0/tool-results/x",
	}
	objects := make([]S3Object, len(paths))
	for i, path := range paths {
		objects[i] = S3Object{URI: root + "/" + path, Size: int64(i + 1), LastModified: time.Unix(int64(i+1), 0), Fingerprint: fmt.Sprintf("value-%d", i)}
	}
	rand.New(rand.NewSource(42)).Shuffle(len(objects), func(i, j int) { objects[i], objects[j] = objects[j], objects[i] })
	oldList := listS3Objects
	t.Cleanup(func() { listS3Objects = oldList })
	listS3Objects = func(string) ([]S3Object, error) { return objects, nil }
	changed := slices.Clone(objects[:len(objects)/2])
	changed[0].Size++
	changed[0].Fingerprint = "changed"
	for _, listing := range [][]S3Object{objects, changed} {
		objects = listing
		original := slices.Clone(objects)
		matcher := claudeS3SidecarMatcher(objects)
		for _, obj := range objects {
			rel, ok := s3RelativePath(root, obj.URI)
			if !ok || !keepClaudeS3Session(rel, strings.Split(rel, "/")) {
				continue
			}
			want, got := linearClaudeSidecars(obj.URI, objects), matcher(obj.URI)
			compare := func(a, b S3Object) int { return strings.Compare(a.URI, b.URI) }
			slices.SortStableFunc(want, compare)
			slices.SortStableFunc(got, compare)
			assert.Equal(t, want, got, obj.URI)
		}
		assert.Equal(t, original, objects)
		scanner := claudeS3Scanner()
		got := s3PrefixScan(root, scanner)
		scanner.Sidecars = func(all []S3Object) func(string) []S3Object {
			return func(uri string) []S3Object { return linearClaudeSidecars(uri, all) }
		}
		assert.Equal(t, s3PrefixScan(root, scanner), got)
	}
}
