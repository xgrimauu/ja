package bench;

import java.util.Arrays;

final class Stats {

    private Stats() {}

    static double[] sorted(double[] samples) {
        double[] copy = samples.clone();
        Arrays.sort(copy);
        return copy;
    }

    static double median(double[] samples) {
        double[] sorted = sorted(samples);
        int mid = sorted.length / 2;
        return sorted.length % 2 == 1 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2;
    }

    static double percentile(double[] sorted, double quantile) {
        return sorted[(int) (sorted.length * quantile)];
    }

    static double mean(double[] samples) {
        return Arrays.stream(samples).average().orElse(Double.NaN);
    }

    static String summary(double[] samples) {
        if (samples.length == 1) {
            return "%7.1f ms".formatted(samples[0]);
        }
        double[] sorted = sorted(samples);
        return "%7.1f ms (min %.1f, max %.1f)".formatted(median(sorted), sorted[0], sorted[sorted.length - 1]);
    }

    static String versus(double[] samples, double[] baseline) {
        double ratio = median(samples) / median(baseline);
        return ratio >= 1 ? "(%.1fx slower)".formatted(ratio) : "(%.1fx faster)".formatted(1 / ratio);
    }
}
