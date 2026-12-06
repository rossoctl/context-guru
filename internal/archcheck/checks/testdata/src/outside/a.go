package outside

// The package is a library package. A copy is no finding, but a constant that the index lacks is.
const maxSessionsCopy = 50000
const Known = 3

const MaxSessions = 7 // want `library constant MaxSessions is not in the h1 index`

const Differs = 4 // want `library constant Differs has another value in the h1 index`

const unexported = 9
