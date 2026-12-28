package app

import (
	"unicode/utf8"

	"github.com/oschwald/maxminddb-golang/v2"
	"google.golang.org/protobuf/encoding/protowire"
)

// Validate local files offline. Comparing with the latest mirror digest would
// incorrectly replace older releases and user-supplied rule sets.
func validGeoData(asset string, data []byte) bool {
	switch asset {
	case "country.mmdb":
		db, err := maxminddb.OpenBytes(data)
		if err != nil {
			return false
		}
		defer db.Close()
		return db.Verify() == nil
	case "geoip.dat", "geosite.dat":
		return validGeoList(data, asset == "geoip.dat")
	default:
		return false
	}
}

// Follow Mihomo's component/geodata/router/config.proto. Walk each list
// without materializing millions of messages. Keep unknown optional fields
// compatible with custom rule providers.
func validGeoList(data []byte, ip bool) bool {
	hasRules := false
	ok := walkGeoFields(data, func(entry geoField) bool {
		if entry.number != 1 {
			return true
		}
		named := false
		valid := walkGeoFields(entry.bytes, func(field geoField) bool {
			switch field.number {
			case 1: // country_code
				named = len(field.bytes) > 0 && utf8.Valid(field.bytes)
				return named
			case 2: // cidr or domain
				hasRules = true
				return validGeoRule(field.bytes, ip)
			}
			return true
		})
		return valid && named
	})
	return ok && hasRules
}

func validGeoRule(data []byte, ip bool) bool {
	var value []byte
	var number uint64
	ok := walkGeoFields(data, func(field geoField) bool {
		switch {
		case ip && field.number == 1, !ip && field.number == 2:
			value = field.bytes // CIDR.ip or Domain.value
			return field.kind == protowire.BytesType
		case ip && field.number == 2, !ip && field.number == 1:
			number = field.integer // CIDR.prefix or Domain.type
			return field.kind == protowire.VarintType
		case !ip && field.number == 3: // Domain.attribute
			return field.kind == protowire.BytesType && walkGeoFields(field.bytes, func(attr geoField) bool {
				return attr.number != 1 || (attr.kind == protowire.BytesType && utf8.Valid(attr.bytes))
			})
		}
		return true
	})
	if ip {
		return ok && (len(value) == 4 || len(value) == 16) && number <= uint64(len(value)*8)
	}
	return ok && number <= 3 && len(value) > 0 && utf8.Valid(value)
}

type geoField struct {
	number  protowire.Number
	kind    protowire.Type
	bytes   []byte
	integer uint64
}

func walkGeoFields(data []byte, visit func(geoField) bool) bool {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return false
		}
		data = data[n:]
		field := geoField{number: num, kind: typ}
		switch typ {
		case protowire.BytesType:
			field.bytes, n = protowire.ConsumeBytes(data)
		case protowire.VarintType:
			field.integer, n = protowire.ConsumeVarint(data)
		default:
			n = protowire.ConsumeFieldValue(num, typ, data)
		}
		if n < 0 || !visit(field) {
			return false
		}
		data = data[n:]
	}
	return true
}
