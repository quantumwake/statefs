// shellWord quotes a word for a POSIX shell when it needs it: a word of
// letters, digits and . _ @ : / - stays as it is; any other word goes in
// single quotes, with each ' written as '\''. Home has the same rule
// (user-ui/src/ui/bits.jsx).
export const shellWord = (w) => (/^[\w.@:/-]+$/.test(w) ? w : `'${String(w).replace(/'/g, "'\\''")}'`)
