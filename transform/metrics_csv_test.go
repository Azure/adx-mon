package transform

import (
	"bytes"
	"encoding/csv"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Azure/adx-mon/pkg/prompb"
	"github.com/Azure/adx-mon/schema"
	"github.com/stretchr/testify/require"
)

func TestMetricsCSVWriter_MarshalCSV(t *testing.T) {
	ts := &prompb.TimeSeries{
		Labels: []*prompb.Label{
			{
				Name:  []byte("__name__"),
				Value: []byte("__redis__"),
			},
			{
				Name:  []byte("measurement"),
				Value: []byte("used_cpu_user_children"),
			},
			{
				Name:  []byte("hostname"),
				Value: []byte("host_1"),
			},
			{
				Name:  []byte("region"),
				Value: []byte("eastus"),
			},
		},

		Samples: []*prompb.Sample{
			{
				Timestamp: 1669112524001,
				Value:     0,
			},
			{
				Timestamp: 1669112525002,
				Value:     1,
			},
			{
				Timestamp: 1669112526003,
				Value:     2,
			},
		},
	}

	var b bytes.Buffer
	w := NewMetricsCSVWriter(&b, nil)
	err := w.MarshalCSV(&prompb.WriteRequest{}, ts)
	require.NoError(t, err)
	require.Equal(t, `Timestamp:datetime,SeriesId:long,Labels:dynamic,Value:real
2022-11-22T10:22:04.001Z,-9070404444212865161,"{""measurement"":""used_cpu_user_children"",""hostname"":""host_1"",""region"":""eastus""}",0
2022-11-22T10:22:05.002Z,-9070404444212865161,"{""measurement"":""used_cpu_user_children"",""hostname"":""host_1"",""region"":""eastus""}",1
2022-11-22T10:22:06.003Z,-9070404444212865161,"{""measurement"":""used_cpu_user_children"",""hostname"":""host_1"",""region"":""eastus""}",2
`, string(w.Bytes()))

}

func TestMetricsCSVWriter_MarshalCSVWithCommonLabels(t *testing.T) {
	seriesLabels := []*prompb.Label{
		{Name: []byte("__name__"), Value: []byte("requests_total")},
		{Name: []byte("hostname"), Value: []byte("host-1")},
		{Name: []byte("region"), Value: []byte("eastus")},
	}
	commonLabels := []*prompb.Label{
		{Name: []byte("adxmon_database"), Value: []byte("Metrics")},
		{Name: []byte("Environment"), Value: []byte("prod")},
		{Name: []byte("measurement"), Value: []byte("requests")},
	}
	materializedLabels := append([]*prompb.Label(nil), seriesLabels...)
	materializedLabels = append(materializedLabels, commonLabels...)
	prompb.Sort(materializedLabels)
	samples := []*prompb.Sample{{Timestamp: 1669112524001, Value: 1}}
	lifted := []Field{
		{Name: "Environment", Source: "Environment", Type: "string"},
		{Name: "Hostname", Source: "hostname", Type: "string"},
		{Name: "Missing", Source: "missing", Type: "string"},
	}

	var materializedBuffer bytes.Buffer
	materializedWriter := NewMetricsCSVWriter(&materializedBuffer, lifted)
	materializedSeries := &prompb.TimeSeries{Labels: materializedLabels, Samples: samples}
	require.NoError(t, materializedWriter.MarshalCSV(&prompb.WriteRequest{}, materializedSeries))

	var commonBuffer bytes.Buffer
	commonWriter := NewMetricsCSVWriter(&commonBuffer, lifted)
	commonSeries := &prompb.TimeSeries{Labels: seriesLabels, Samples: samples}
	commonRequest := &prompb.WriteRequest{CommonLabels: commonLabels}
	require.NoError(t, commonWriter.MarshalCSV(commonRequest, commonSeries))

	require.Equal(t, materializedBuffer.String(), commonBuffer.String())
}

func TestMetricsCSVWriter_MarshalCSVWithCommonLabelsAppliesFilterAndLiftsKeptCommonLabel(t *testing.T) {
	series := &prompb.TimeSeries{
		Labels: []*prompb.Label{
			{Name: []byte("__name__"), Value: []byte("requests_total")},
			{Name: []byte("region"), Value: []byte("eastus")},
		},
		Samples: []*prompb.Sample{{Timestamp: 1669112524001, Value: 1}},
	}
	request := &prompb.WriteRequest{
		CommonLabels: []*prompb.Label{
			{Name: []byte("Environment"), Value: []byte("prod")},
			{Name: []byte("Secret"), Value: []byte("hidden")},
		},
		LabelFilter: &prompb.LabelFilter{Drop: []prompb.LabelDropRule{{
			Metric: regexp.MustCompile("^requests_total$"),
			Label:  regexp.MustCompile("^Secret$"),
		}}},
	}
	materialized := &prompb.TimeSeries{
		Labels: []*prompb.Label{
			{Name: []byte("__name__"), Value: []byte("requests_total")},
			{Name: []byte("Environment"), Value: []byte("prod")},
			{Name: []byte("region"), Value: []byte("eastus")},
		},
		Samples: series.Samples,
	}
	lifted := []Field{
		{Name: "Environment", Source: "Environment", Type: "string"},
		{Name: "Region", Source: "region", Type: "string"},
	}

	var expected bytes.Buffer
	require.NoError(t, NewMetricsCSVWriter(&expected, lifted).MarshalCSV(&prompb.WriteRequest{}, materialized))
	var actual bytes.Buffer
	require.NoError(t, NewMetricsCSVWriter(&actual, lifted).MarshalCSV(request, series))

	require.Equal(t, expected.String(), actual.String())
	require.Contains(t, actual.String(), ",1,prod,eastus\n", "kept common label should populate its lifted column")
}

func BenchmarkMetricsCSVWriter_MarshalCSV(b *testing.B) {
	ts := &prompb.TimeSeries{
		Labels: []*prompb.Label{
			{
				Name:  []byte("__name__"),
				Value: []byte("__redis__"),
			},
			{
				Name:  []byte("measurement"),
				Value: []byte("used_cpu_user_children"),
			},
			{
				Name:  []byte("hostname"),
				Value: []byte("host_1"),
			},
			{
				Name:  []byte("region"),
				Value: []byte("eastus"),
			},
		},

		Samples: []*prompb.Sample{
			{
				Timestamp: 1669112524001,
				Value:     0,
			},
			{
				Timestamp: 1669112525002,
				Value:     1,
			},
			{
				Timestamp: 1669112526003,
				Value:     2,
			},
		},
	}

	buf := bytes.NewBuffer(make([]byte, 0, 64*1024))
	w := NewMetricsCSVWriter(buf, []Field{
		{Name: "Region", Source: "region", Type: "string"},
		{Name: "Hostname", Source: "hostname", Type: "string"},
		{Name: "Bar", Source: "bar", Type: "string"},
	})
	b.ResetTimer()
	request := &prompb.WriteRequest{}

	for b.Loop() {
		w.MarshalCSV(request, ts)
		buf.Reset()
	}
}

func TestMetricsCSVWriter_MarshalCSV_LiftLabel(t *testing.T) {
	ts := &prompb.TimeSeries{
		Labels: []*prompb.Label{
			{
				Name:  []byte("__name__"),
				Value: []byte("__redis__"),
			},
			{
				Name:  []byte("hostname"),
				Value: []byte("host_1"),
			},
			{
				Name:  []byte("measurement"),
				Value: []byte("used_cpu_user_children"),
			},
			{
				Name:  []byte("region"),
				Value: []byte("eastus"),
			},
		},

		Samples: []*prompb.Sample{
			{
				Timestamp: 1669112524001,
				Value:     0,
			},
		},
	}

	mapping := schema.DefaultMetricsMapping
	mapping = mapping.AddStringMapping("Zip")
	mapping = mapping.AddStringMapping("Zap")
	mapping = mapping.AddStringMapping("Region")
	mapping = mapping.AddStringMapping("Hostname")
	mapping = mapping.AddStringMapping("Bar")

	var b bytes.Buffer
	w := NewMetricsCSVWriterWithSchema(&b, []Field{
		{Name: "Zip", Source: "zip", Type: "string"},
		{Name: "Zap", Source: "zap", Type: "string"},
		{Name: "Region", Source: "region", Type: "string"},
		{Name: "Hostname", Source: "hostname", Type: "string"},
		{Name: "Bar", Source: "bar", Type: "string"},
	}, mapping)

	err := w.MarshalCSV(&prompb.WriteRequest{}, ts)
	require.NoError(t, err)
	require.Equal(t, `Timestamp:datetime,SeriesId:long,Labels:dynamic,Value:real,Zip:string,Zap:string,Region:string,Hostname:string,Bar:string
2022-11-22T10:22:04.001Z,1265838189064375029,"{""measurement"":""used_cpu_user_children""}",0,,host_1,eastus,,
`, b.String())
}

func TestMetricsCSVWriter_MarshalCSV_LiftLabelQuotesSpecialCharacters(t *testing.T) {
	ts := &prompb.TimeSeries{
		Labels: []*prompb.Label{
			{Name: []byte("__name__"), Value: []byte("m")},
			{Name: []byte("hostname"), Value: []byte(`host,"1"`)},
			{Name: []byte("region"), Value: []byte("east\nus")},
		},
		Samples: []*prompb.Sample{{Timestamp: 1669112524001, Value: 0}},
	}

	mapping := schema.DefaultMetricsMapping
	mapping = mapping.AddStringMapping("Hostname")
	mapping = mapping.AddStringMapping("Region")

	var b bytes.Buffer
	w := NewMetricsCSVWriterWithSchema(&b, []Field{
		{Name: "Hostname", Source: "hostname", Type: "string"},
		{Name: "Region", Source: "region", Type: "string"},
	}, mapping)
	require.NoError(t, w.MarshalCSV(&prompb.WriteRequest{}, ts))

	records, err := csv.NewReader(&b).ReadAll()
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, []string{"Hostname:string", "Region:string"}, records[0][4:])
	require.Equal(t, []string{`host,"1"`, "east\nus"}, records[1][4:])
}

func TestMetricsCSVWriter_MarshalCSVValuePrecision(t *testing.T) {
	values := []struct {
		in   float64
		want string
	}{
		{0, "0"},
		{2, "2"},
		{-3.25, "-3.25"},
		{1234567, "1234567"},
		{1e-6, "0.000001"},
		{1e-9, "1e-09"},
		{3e-11, "3e-11"},
		{0.30000000000000004, "0.30000000000000004"},
		{123456.78901234567, "123456.78901234567"},
		{math.Pi * 1e-12, "3.141592653589793e-12"},
		{1.2345678901234568e-10, "1.2345678901234568e-10"},
		{math.MaxFloat64, "1.7976931348623157e+308"},
		{math.SmallestNonzeroFloat64, "5e-324"},
		{1.5e-254, "1.5e-254"},
		{-7e-12, "-7e-12"},
		{1e21, "1e+21"},
		{math.NaN(), "NaN"},
		{math.Inf(1), "+Inf"},
		{math.Inf(-1), "-Inf"},
	}

	for _, tc := range values {
		ts := &prompb.TimeSeries{
			Labels:  []*prompb.Label{{Name: []byte("__name__"), Value: []byte("ber")}},
			Samples: []*prompb.Sample{{Timestamp: 1669112524001, Value: tc.in}},
		}

		var b bytes.Buffer
		w := NewMetricsCSVWriter(&b, nil)
		require.NoError(t, w.MarshalCSV(&prompb.WriteRequest{}, ts))

		lines := strings.Split(strings.TrimSuffix(string(w.Bytes()), "\n"), "\n")
		fields := strings.Split(lines[len(lines)-1], ",")
		got := fields[len(fields)-1]
		require.Equal(t, tc.want, got)

		if !math.IsNaN(tc.in) {
			parsed, err := strconv.ParseFloat(got, 64)
			require.NoError(t, err)
			require.Equal(t, tc.in, parsed)
		}
	}
}
