package server

// The ranked record table maps each record identifier used on the
// wire to the game statistic that supplies its value. Identifiers
// are the one-based positions of the game's ranked-record list;
// entries the game marks with no statistic (0xFFFF) are unsupported
// and are never selected. Only supported records take part in the
// weekly selection. -1 marks an unsupported entry.
var terminalRankedGameStats = []int{
	74, 77, 79, 80,
	-1, -1, -1, -1, -1, -1, -1, -1, -1, -1,
	91, 92, 93, 94, 95, 96, 97, 98, 99, 100, 101,
	5, 0, 8, 9, 10, 11, 12, 13, 15, 16, 20, 22, 23, 24, 25, 27, 28, 29, 30, 36, 41, 42, 45,
	114, 115, 116, 117, 46, 118, 47, 48, 49, 50, 51, 52, 53, 54, 55, 56, 57, 58, 59, 60, 61, 62, 63, 64, 65, 66, 67, 68, 69, 70, 119, 120, 71,
	-1, -1, -1, -1, -1, -1,
}
