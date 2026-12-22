go-ntfs v0.2.1 (www.velocidex.com/golang/go-ntfs, see LICENSE), with two
corrections (22 December 2026), both marked "Unirea" in the code:

- parser/easy.go: a file whose place on the disk takes more than 21 file
  table records was cut short; a record holding a single cluster ended the
  file early.
- parser/mft.go: a folder whose index is in several pieces was listed only in
  part.

The tests are in internal/imaging/systemfiles_linux_test.go.
