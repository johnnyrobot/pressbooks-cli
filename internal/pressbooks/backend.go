package pressbooks

// perHostConcurrency is this package's single answer to "how many requests
// may this client keep in flight against one Pressbooks host at once": the
// catalog crawl and ExportFormats both bound their own fan-out through it.
// The cli package owns the separate, coarser fan-out across different backends.
const perHostConcurrency = 4
