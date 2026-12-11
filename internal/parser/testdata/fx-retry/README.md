# fx retry fixture

The tool-call shape and complete successful result payloads come from the
[captured fx v0.0.13 session](../fx/README.md). The calls were reordered and
repeated under new IDs, with controlled failed, missing-status, pending, and
clipped results. These edits exercise exact positions, same-input matching,
and the distinction between a successful status and a fully retained result.
