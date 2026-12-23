package archiver

import "testing"

func TestWindowsOwnFile(t *testing.T) {
	for p, want := range map[string]bool{
		`C:\hiberfil.sys`: true, `c:\HIBERFIL.SYS`: true, `D:\pagefile.sys`: true, `C:\swapfile.sys`: true,
		`C:\System Volume Information\{11111111-2222-3333-4444-555555555555}{3808876b-c176-4e48-b7ae-04046e6cc752}`: true,
		`C:\System Volume Information\tracking.log`:                                                                 false,
		`C:\Firma\hiberfil.sys`:       false, // somebody's own copy
		`C:\hiberfil.sys.txt`:         false,
		`\\server\share\pagefile.sys`: false,
		`/srv/pagefile.sys`:           false,
		`C:\`:                         false,
	} {
		if got := windowsOwnFile(p); got != want {
			t.Errorf("%s: %v, want %v", p, got, want)
		}
	}
}
