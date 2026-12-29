namespace FluxArena.Tests;

/// <summary>
/// One thread with a SynchronizationContext that runs what is posted to it in order, as Unity's main thread does.
/// </summary>
public sealed class MainThread : SynchronizationContext
{
    private readonly System.Collections.Concurrent.BlockingCollection<(SendOrPostCallback, object?)> posted = [];

    /// <summary>What a callback threw to it: Unity logs such an exception and goes on.</summary>
    public List<Exception> Logged { get; } = [];

    public override void Post(SendOrPostCallback d, object? state)
    {
        try
        {
            posted.Add((d, state));
        }
        catch (InvalidOperationException)
        {
            // the test is over
        }
    }

    /// <summary>Unity's answers a new one too.</summary>
    public override SynchronizationContext CreateCopy() => this;

    /// <summary>Runs a test on such a thread, and answers when it has ended.</summary>
    public static Task Run(Func<MainThread, Task> test)
    {
        var done = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var thread = new Thread(() =>
        {
            var main = new MainThread();
            SetSynchronizationContext(main);
            var running = test(main);
            running.ContinueWith(_ => main.posted.CompleteAdding(), TaskScheduler.Default);
            foreach (var (d, state) in main.posted.GetConsumingEnumerable())
            {
                try
                {
                    d(state);
                }
                catch (Exception e)
                {
                    main.Logged.Add(e);
                }
            }
            if (running.IsFaulted) done.SetException(running.Exception!.InnerExceptions);
            else done.SetResult();
        }) { IsBackground = true };
        thread.Start();
        return done.Task;
    }
}
