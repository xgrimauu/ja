package bench;

import java.util.Arrays;

final class Stats {

    private Stats() {}

    static double[] sorted(double[] samples) {
        double[] sortedCopy = samples.clone();
        Arrays.sort(sortedCopy);
        return sortedCopy;
    }

    static double median(double[] samples) {
        double[] sortedSamples = sorted(samples);
        int middleIndex = sortedSamples.length / 2;
        return sortedSamples.length % 2 == 1
                ? sortedSamples[middleIndex]
                : (sortedSamples[middleIndex - 1] + sortedSamples[middleIndex]) / 2;
    }

    static double percentile(double[] sortedSamples, double quantile) {
        return sortedSamples[(int) (sortedSamples.length * quantile)];
    }

    static double mean(double[] samples) {
        return Arrays.stream(samples).average().orElse(Double.NaN);
    }

    static String summary(double[] samples) {
        if (samples.length == 1) {
            return "%7.1f ms".formatted(samples[0]);
        }
        double[] sortedSamples = sorted(samples);
        return "%7.1f ms (min %.1f, max %.1f)".formatted(median(sortedSamples), sortedSamples[0], sortedSamples[sortedSamples.length - 1]);
    }

    static String versus(double[] samples, double[] baseline) {
        double ratio = median(samples) / median(baseline);
        return ratio >= 1 ? "(%.1fx slower)".formatted(ratio) : "(%.1fx faster)".formatted(1 / ratio);
    }
}
