package memdev

import (
	"fmt"

	"github.com/SilenWang/fydetab-flash-web/internal/gpt"
)

// Part is one partition a test GPT should describe.
type Part struct {
	Name    string
	First   uint64
	Sectors uint64
}

// WriteGPT lays a valid primary + backup GPT on the device and fills each
// partition with 0xAA, so a probe can tell "allocated data" from "free/zero".
func (d *Device) WriteGPT(parts []Part, diskSectors uint64) error {
	entries := make([]gpt.Entry, 0, len(parts))
	for _, p := range parts {
		if p.Sectors == 0 {
			return fmt.Errorf("memdev: partition %q has zero sectors", p.Name)
		}
		entries = append(entries, gpt.Entry{
			Index: len(entries), Name: p.Name,
			FirstLBA: p.First, LastLBA: p.First + p.Sectors - 1, Sectors: p.Sectors, Known: true,
		})
	}
	lay := &gpt.Layout{
		DiskSectors:      diskSectors,
		DiskKnown:        true,
		FirstUsableLBA:   gpt.FirstUsableLBA,
		LastUsableLBA:    diskSectors - gpt.FirstUsableLBA,
		BackupEntriesLBA: diskSectors - gpt.EntriesSectors - 1,
		BackupHeaderLBA:  diskSectors - 1,
		Entries:          entries,
	}
	img, err := gpt.Encode(lay, gpt.EncodeOptions{Seed: "p9-test"})
	if err != nil {
		return err
	}
	d.CopyAt(0, img.Primary)
	d.CopyAt(img.BackupLBA, img.Backup)
	for _, p := range parts {
		d.FillRange(p.First, p.Sectors, 0xAA)
	}
	return nil
}
