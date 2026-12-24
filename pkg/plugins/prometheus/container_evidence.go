package prometheus

import (
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/consize-oss/consize/pkg/evidence"
	"github.com/consize-oss/consize/pkg/plugin"
)

// Container summaries reuse already ownership-validated series and the same
// source-quality context. No extra provider queries or aggregate apportionment.
func containerRecords(template evidence.Record, raw []Series, cfg MappingConfig, key, stat string, step time.Duration, minimum int) ([]evidence.Record, error) {
	if key != "cpu_cores" && key != "memory_working_set_bytes" {
		return nil, nil
	}
	byName := map[string][]Series{}
	for _, series := range raw {
		name := series.Metric[cfg.Container]
		if name != "" {
			byName[name] = append(byName[name], series)
		}
	}
	names := []string{}
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := []evidence.Record{}
	for _, name := range names {
		rows, discarded := reduceMapped(key, byName[name], cfg, 1)
		values := []float64{}
		times := map[int64]bool{}
		for _, row := range rows {
			for _, point := range row.Points {
				if point.Timestamp.Before(template.WindowStart) || point.Timestamp.After(template.WindowEnd) || !validMeasurement(key, point.Value) || math.IsNaN(point.Value) || math.IsInf(point.Value, 0) {
					discarded++
					continue
				}
				values = append(values, point.Value)
				times[point.Timestamp.UnixNano()] = true
			}
		}
		timestamps := []int64{}
		for t := range times {
			timestamps = append(timestamps, t)
		}
		sort.Slice(timestamps, func(i, j int) bool { return timestamps[i] < timestamps[j] })
		var first, last time.Time
		gap := time.Duration(0)
		if len(timestamps) > 0 {
			first = time.Unix(0, timestamps[0]).UTC()
			last = time.Unix(0, timestamps[len(timestamps)-1]).UTC()
			for i := 1; i < len(timestamps); i++ {
				d := time.Duration(timestamps[i] - timestamps[i-1])
				if d > gap {
					gap = d
				}
			}
		}
		r := template
		r.ID = ""
		r.Signal = plugin.ContainerSignal(name, key+"_"+stat)
		r.Value = nil
		r.SampleCount = len(values)
		r.Quality = evidence.Valid
		if len(values) == 0 {
			r.Quality = evidence.Missing
		} else {
			r.Value = evidence.Number(statisticValue(append([]float64(nil), values...), stat))
			if template.CollectedAt.Sub(last) > 2*step {
				r.Quality = evidence.Stale
			} else if len(values) < minimum || discarded > 0 || float64(len(times))/float64(int(template.WindowEnd.Sub(template.WindowStart)/step)+1) < .9 {
				r.Quality = evidence.Partial
			}
		}
		// Preserve stronger parent failures rather than promoting ambiguous mappings.
		if template.Quality == evidence.Unavailable || template.Quality == evidence.Invalid {
			r.Quality = template.Quality
			r.Value = nil
		}
		r.Extensions = map[string]string{}
		for k, v := range template.Extensions {
			r.Extensions[k] = v
		}
		delete(r.Extensions, "mapping_excluded")
		r.Extensions["mapping_container"] = name
		r.Extensions["aggregation_rule"] = "max-pod-single-container"
		r.Extensions["first_sample"] = first.Format(time.RFC3339Nano)
		r.Extensions["last_sample"] = last.Format(time.RFC3339Nano)
		r.Extensions["actual_points"] = strconv.Itoa(len(times))
		r.Extensions["max_gap"] = gap.String()
		r.Extensions["discarded_evaluation_points"] = strconv.Itoa(discarded)
		sealed, err := evidence.Seal(r)
		if err != nil {
			return nil, err
		}
		out = append(out, sealed)
	}
	return out, nil
}
