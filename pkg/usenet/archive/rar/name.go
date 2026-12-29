package rar

import (
	"bytes"
	"unicode/utf16"
)

const (
	nameOpLow      = 0
	nameOpHigh     = 1
	nameOpWide     = 2
	nameOpCopy     = 3
	nameOpBits     = 2
	nameFlagBits   = 8
	nameWideLen    = 2
	nameHeaderLen  = 2
	nameRunMask    = 0x7f
	nameRunShifted = 0x80
	nameRunMin     = 2
)

func unicodeName(field []byte) string {
	oem, enc, found := bytes.Cut(field, []byte{0})
	if !found {
		return string(field)
	}
	if len(enc) < nameHeaderLen {
		return string(oem)
	}
	d := nameDecoder{oem: oem, enc: enc[1:], high: uint16(enc[0]) << nameFlagBits}
	for len(d.units) < len(oem) {
		if !d.step() {
			break
		}
	}
	return string(utf16.Decode(d.units))
}

type nameDecoder struct {
	oem      []byte
	enc      []byte
	high     uint16
	units    []uint16
	flags    byte
	flagBits int
}

func (d *nameDecoder) next() (byte, bool) {
	if len(d.enc) == 0 {
		return 0, false
	}
	b := d.enc[0]
	d.enc = d.enc[1:]
	return b, true
}

func (d *nameDecoder) step() bool {
	if d.flagBits == 0 {
		flags, ok := d.next()
		if !ok {
			return false
		}
		d.flags, d.flagBits = flags, nameFlagBits
	}
	op := d.flags >> (nameFlagBits - nameOpBits)
	d.flags <<= nameOpBits
	d.flagBits -= nameOpBits

	switch op {
	case nameOpLow, nameOpHigh:
		low, ok := d.next()
		if !ok {
			return false
		}
		unit := uint16(low)
		if op == nameOpHigh {
			unit |= d.high
		}
		d.units = append(d.units, unit)
	case nameOpWide:
		if len(d.enc) < nameWideLen {
			return false
		}
		d.units = append(d.units, uint16(d.enc[0])|uint16(d.enc[1])<<nameFlagBits)
		d.enc = d.enc[nameWideLen:]
	case nameOpCopy:
		return d.copyRun()
	}
	return true
}

func (d *nameDecoder) copyRun() bool {
	run, ok := d.next()
	if !ok {
		return false
	}
	n := min(int(run&nameRunMask)+nameRunMin, len(d.oem)-len(d.units))
	src := d.oem[len(d.units) : len(d.units)+n]
	if run&nameRunShifted == 0 {
		for _, c := range src {
			d.units = append(d.units, uint16(c))
		}
		return true
	}
	shift, ok := d.next()
	if !ok {
		return false
	}
	for _, c := range src {
		d.units = append(d.units, uint16(c+shift)|d.high)
	}
	return true
}
