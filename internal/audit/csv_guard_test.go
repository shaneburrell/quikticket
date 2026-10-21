package audit

import "testing"

func TestCsvCellNeutralizesFormulaLeads(t *testing.T) {
	cases := map[string]string{
		``:           ``,
		`plain`:      `plain`,
		`"quoted"`:   `"quoted"`,
		`=1+1`:       `'=1+1`,
		`+1`:         `'+1`,
		`-1`:         `'-1`,
		`@SUM(A1)`:   `'@SUM(A1)`,
		"\tTABlead":  "'\tTABlead",
		"\rCRlead":   "'\rCRlead",
		`x =y`:       `x =y`, // only the FIRST character matters
		`INC-1001`:   `INC-1001`,
		`-dash text`: `'-dash text`,
	}
	for in, want := range cases {
		if got := csvCell(in); got != want {
			t.Errorf("csvCell(%q) = %q, want %q", in, got, want)
		}
	}
}
