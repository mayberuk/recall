# recall benchmark results

AMD Ryzen 9 9950X3D 16-Core Processor · 32 cores · linux/amd64 · go1.25.5  
measured 2026-12-24T13:10:59Z

Every number here comes from a corpus generated from a seed (`internal/corpusgen`),
never from a session store, so a run on another machine measures the same bytes.
Small is about 5 MB and Medium about 50 MB of transcript.

## The corpus these numbers came from

| corpus | files | on disk | turns | conversation | invocation | result |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| small | 17 | 5.2 MB | 2,972 | 594 turns / 0.6 MB | 1,189 turns / 0.3 MB | 1,189 turns / 2.9 MB |
| medium | 56 | 52.0 MB | 29,564 | 5,898 turns / 6.0 MB | 11,833 turns / 3.1 MB | 11,833 turns / 28.5 MB |

The generator reproduces the tier shape of a working session store: conversation, invocation and result hold 20.0% / 40.5% / 39.5% of the turns and 16.1% / 8.4% / 75.5% of the bytes in the store internal/corpusgen measured, and every corpus above lands within 2% of each of those six shares.
Tool output is most of a real store and none of what recall searches by default,
so an all-tier number below costs several times its conversation-tier neighbour,
as it does on a real machine.

The generator is denser than a real store, though: about 72% of this corpus's
on-disk bytes strip into text, where a real store measured at 1,402 MB of JSONL
yielded only 244 MB, roughly 17%. The tier ratio above still holds, so the
all-tier-versus-conversation-tier comparison is sound — but an absolute figure
like a cold-strip time does not transfer directly to a real machine, because
50 MB of this corpus holds several times the searchable text that 50 MB of a
real store does.

## Micro benchmarks

| benchmark | corpus | ns/op | B/op | allocs/op |
| --- | --- | ---: | ---: | ---: |
| `BenchmarkArchive/medium/cold` | medium | 156,201,821 | 137,290,909 | 676,991 |
| `BenchmarkArchive/medium/warm` | medium | 412,570 | 418,669 | 992 |
| `BenchmarkArchive/small/cold` | small | 60,072,024 | 20,287,464 | 69,129 |
| `BenchmarkArchive/small/warm` | small | 153,249 | 282,412 | 519 |
| `BenchmarkLoad/medium/all-tiers` | medium | 1,568,421 | 738,841 | 63 |
| `BenchmarkLoad/medium/conversation` | medium | 348,804 | 476,426 | 38 |
| `BenchmarkLoad/small/all-tiers` | small | 258,514 | 710,185 | 63 |
| `BenchmarkLoad/small/conversation` | small | 104,499 | 472,502 | 38 |
| `BenchmarkRank/medium/pack` | medium | 3,509,407 | 3,169,184 | 4,973 |
| `BenchmarkRank/medium/score` | medium | 2,021,149 | 283,080 | 181 |
| `BenchmarkRank/small/pack` | small | 310,080 | 266,200 | 618 |
| `BenchmarkRank/small/score` | small | 196,008 | 36,832 | 99 |
| `BenchmarkSearch/medium/conjunction` | medium | 816,127 | 5,536,036 | 785 |
| `BenchmarkSearch/medium/miss` | medium | 1,360,152 | 817,386 | 662 |
| `BenchmarkSearch/medium/phrase` | medium | 394,112 | 802,439 | 654 |
| `BenchmarkSearch/medium/relaxed` | medium | 233,024 | 769,714 | 578 |
| `BenchmarkSearch/medium/single-common-term` | medium | 534,647 | 3,641,248 | 751 |
| `BenchmarkSearch/medium/single-term` | medium | 236,292 | 767,472 | 559 |
| `BenchmarkSearch/medium/single-term-all-tiers` | medium | 894,993 | 790,877 | 567 |
| `BenchmarkSearch/small/conjunction` | small | 281,427 | 549,396 | 173 |
| `BenchmarkSearch/small/miss` | small | 625,974 | 113,811 | 164 |
| `BenchmarkSearch/small/phrase` | small | 103,569 | 105,430 | 150 |
| `BenchmarkSearch/small/relaxed` | small | 72,892 | 101,533 | 150 |
| `BenchmarkSearch/small/single-common-term` | small | 154,506 | 401,231 | 161 |
| `BenchmarkSearch/small/single-term` | small | 66,079 | 100,941 | 138 |
| `BenchmarkSearch/small/single-term-all-tiers` | small | 254,129 | 106,472 | 142 |
| `BenchmarkStrip/medium/cold` | medium | 107,440,701 | 67,983,058 | 424,743 |
| `BenchmarkStrip/medium/incremental` | medium | 1,095,935 | 725,450 | 4,113 |
| `BenchmarkStrip/small/cold` | small | 10,800,811 | 6,827,524 | 42,531 |
| `BenchmarkStrip/small/incremental` | small | 100,520 | 68,162 | 261 |
| `BenchmarkStripRecord/medium` | medium | 3,345 | 2,880 | 18 |
| `BenchmarkStripRecord/small` | small | 3,401 | 2,880 | 18 |

## Scenarios

The built binary, invoked end to end. Allocation figures belong to the micro
table above: a scenario measures another process, where the comparable costs
are wall clock, the size of the answer, and the memory the process reached.

| scenario | corpus | wall clock | output bytes | peak RSS |
| --- | --- | ---: | ---: | ---: |
| `recall find bare` | small | 1.8 ms | 485 | 11.4 MB |
| `recall find --all` | small | 1.7 ms | 487 | 12.4 MB |
| `recall find --results` | small | 3.3 ms | 460 | 17.2 MB |
| `recall find --tools` | small | 1.7 ms | 495 | 12.4 MB |
| `recall find --brief` | small | 1.6 ms | 385 | 11.4 MB |
| `recall find --json` | small | 1.7 ms | 1,524 | 11.9 MB |
| `recall find --format jsonl` | small | 1.7 ms | 1,044 | 11.9 MB |
| `recall find --ids` | small | 1.6 ms | 37 | 11.4 MB |
| `recall find --all-terms` | small | 1.6 ms | 485 | 11.4 MB |
| `recall find --not` | small | 1.7 ms | 535 | 11.1 MB |
| `recall find --since` | small | 1.6 ms | 538 | 11.7 MB |
| `recall find --author` | small | 1.5 ms | 538 | 11.4 MB |
| `recall find --repo` | small | 1.6 ms | 485 | 11.2 MB |
| `recall find --limit` | small | 1.6 ms | 485 | 11.4 MB |
| `recall find --words` | small | 1.8 ms | 513 | 10.9 MB |
| `recall find --all --words` | small | 2.1 ms | 516 | 12.1 MB |
| `recall turns bare` | small | 1.5 ms | 545 | 11.4 MB |
| `recall turns --budget` | small | 1.9 ms | 545 | 11.4 MB |
| `recall turns --brief` | small | 1.8 ms | 373 | 11.4 MB |
| `recall show bare` | small | 2.1 ms | 8,167 | 13.6 MB |
| `recall show --chars` | small | 2.1 ms | 2,451 | 13.2 MB |
| `recall when` | small | 1.6 ms | 568 | 11.4 MB |
| `recall doctor` | small | 54.9 ms | 863 | 32.4 MB |
| `recall guide` | small | 1.1 ms | 4,080 | 9.7 MB |
| `recall find bare` | medium | 2.7 ms | 484 | 13.9 MB |
| `recall find --all` | medium | 3.2 ms | 485 | 15.6 MB |
| `recall find --results` | medium | 4.9 ms | 460 | 19.9 MB |
| `recall find --tools` | medium | 2.9 ms | 493 | 14.6 MB |
| `recall find --brief` | medium | 2.4 ms | 383 | 13.4 MB |
| `recall find --json` | medium | 2.6 ms | 1,525 | 13.7 MB |
| `recall find --format jsonl` | medium | 2.7 ms | 1,041 | 13.4 MB |
| `recall find --ids` | medium | 2.3 ms | 37 | 13.6 MB |
| `recall find --all-terms` | medium | 2.3 ms | 484 | 13.7 MB |
| `recall find --not` | medium | 2.4 ms | 534 | 13.2 MB |
| `recall find --since` | medium | 2.4 ms | 537 | 13.3 MB |
| `recall find --author` | medium | 2.4 ms | 537 | 13.4 MB |
| `recall find --repo` | medium | 2.4 ms | 484 | 13.4 MB |
| `recall find --limit` | medium | 2.4 ms | 484 | 13.1 MB |
| `recall find --words` | medium | 2.6 ms | 513 | 13.4 MB |
| `recall find --all --words` | medium | 3.2 ms | 516 | 15.9 MB |
| `recall turns bare` | medium | 2.5 ms | 544 | 12.9 MB |
| `recall turns --budget` | medium | 2.5 ms | 544 | 13.1 MB |
| `recall turns --brief` | medium | 2.4 ms | 371 | 13.9 MB |
| `recall show bare` | medium | 3.1 ms | 8,203 | 17.2 MB |
| `recall show --chars` | medium | 2.7 ms | 2,454 | 16.7 MB |
| `recall when` | medium | 2.4 ms | 567 | 13.7 MB |
| `recall doctor` | medium | 173.7 ms | 869 | 128.0 MB |
| `recall guide` | medium | 1.2 ms | 4,080 | 9.6 MB |

## Gates

| gate | corpus | limit | measured | verdict |
| --- | --- | ---: | ---: | --- |
| find, conversation tier | medium | 250.0 ms | 0.4 ms | within |
| find, all tiers | medium | 1200.0 ms | 1.4 ms | within |
| cold strip of the whole corpus | medium | 4000.0 ms | 110.7 ms | within |
| cold archive build | medium | 4000.0 ms | 106.0 ms | within |
| incremental archive update | medium | 1500.0 ms | 0.4 ms | within |
| archive load, conversation tier | medium | 195.0 ms | 0.2 ms | within |
| archive load, all tiers | medium | 890.0 ms | 0.6 ms | within |
