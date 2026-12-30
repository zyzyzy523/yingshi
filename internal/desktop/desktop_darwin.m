#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <dlfcn.h>
#import <pthread.h>
#import <stdlib.h>
#import <stdatomic.h>

static WKWebView* yingshiWebView = nil;
static BOOL closing = NO;
static NSPanel* pipWindow = nil;
static const CGFloat pipBarHeight = 36;
static void setVideoPiP(BOOL active);
static void silencePlayer(void);

// The system buttons and draggable title bar sit over the page background.
// Reserve the actual title bar height, including when leaving full screen.
static NSString* windowInsetScript(NSWindow* window) {
    CGFloat inset = (window.styleMask & NSWindowStyleMaskFullScreen) ? 0 :
        NSHeight(window.frame) - NSMaxY(window.contentLayoutRect);
    return [NSString stringWithFormat:
        @"document.documentElement.style.setProperty('--window-top', '%.0fpx')", inset];
}

static void finishClosing(void) {
    if (!NSApp.running) return;
    [NSApp stop:nil];
    [NSApp postEvent:[NSEvent otherEventWithType:NSEventTypeApplicationDefined
        location:NSZeroPoint modifierFlags:0 timestamp:0 windowNumber:0
        context:nil subtype:0 data1:0 data2:0] atStart:YES];
}

static void beginClosing(void) {
    if (closing) return;
    closing = YES;
    [pipWindow orderOut:nil];
    [yingshiWebView.window orderOut:nil];
    silencePlayer();
    [yingshiWebView pauseAllMediaPlaybackWithCompletionHandler:nil];
    // Keep the event loop and local API alive for the last history write.
    // A suspended or crashed WebContent process must not block termination.
    [yingshiWebView callAsyncJavaScript:
        @"if (typeof saveHistory === 'function') await saveHistory(true);"
        arguments:nil inFrame:nil inContentWorld:WKContentWorld.pageWorld
        completionHandler:^(id result, NSError* error) { finishClosing(); }];
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 250 * NSEC_PER_MSEC),
                   dispatch_get_main_queue(), ^{ finishClosing(); });
}

static void showMainWindow(void) {
    if (closing) return;
    NSWindow *window = yingshiWebView.window;
    if (window.isMiniaturized) [window deminiaturize:nil];
    [window makeKeyAndOrderFront:nil];
}

@interface YingshiWindowDelegate : NSObject <NSWindowDelegate, NSApplicationDelegate>
@end

@implementation YingshiWindowDelegate
- (NSSize)windowWillResize:(NSWindow*)window toSize:(NSSize)size {
    if (window != pipWindow) return size;
    NSRect content = [window contentRectForFrameRect:NSMakeRect(0, 0, size.width, size.height)];
    // Keep the video at 16:9 while the controls stay at a constant height.
    CGFloat width = NSWidth(content), height = NSHeight(content) - pipBarHeight;
    if (fabs(height - (NSHeight(window.contentView.bounds) - pipBarHeight)) >
        fabs(width - NSWidth(window.contentView.bounds))) width = height * 16/9;
    content.size.width = MAX(240, round(width));
    content.size.height = round(content.size.width * 9/16) + pipBarHeight;
    return [window frameRectForContentRect:content].size;
}
- (BOOL)windowShouldClose:(id)sender {
    if (sender == pipWindow) {
        showMainWindow();
        [yingshiWebView evaluateJavaScript:@"window.dispatchEvent(new Event('leavevlcpip'))" completionHandler:nil];
        return NO;
    }
    // Closing the main window hides it, while the page releases its decoder
    // and media buffers. A deliberate PiP session remains alive on its own.
    [sender orderOut:nil];
    [yingshiWebView evaluateJavaScript:@"window.dispatchEvent(new Event('windowclose'))" completionHandler:nil];
    return NO;
}
- (BOOL)applicationShouldHandleReopen:(NSApplication*)sender hasVisibleWindows:(BOOL)flag {
    // A floating player can be visible while the main window is hidden.
    showMainWindow();
    return NO;
}
- (BOOL)applicationShouldTerminateAfterLastWindowClosed:(NSApplication*)sender {
    return NO;
}
- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication*)sender {
    beginClosing();
    return NSTerminateCancel;
}
- (void)windowDidEnterFullScreen:(NSNotification*)notification {
    [yingshiWebView evaluateJavaScript:windowInsetScript(notification.object) completionHandler:nil];
}
- (void)windowDidExitFullScreen:(NSNotification*)notification {
    [yingshiWebView evaluateJavaScript:windowInsetScript(notification.object) completionHandler:nil];
}
@end

static YingshiWindowDelegate* yingshiDelegate = nil;
static NSView* yingshiVideoView = nil;
static NSView* seekOverlay = nil;
static NSProgressIndicator* seekSpinner = nil;
static char videoCrop[64] = "";

// WKWebView would otherwise consume drags in the transparent title bar.
@interface YingshiTitleBar : NSView
@end

@implementation YingshiTitleBar
- (void)mouseDown:(NSEvent*)event {
    if (event.clickCount == 2) [self.window performZoom:nil];
    else [self.window performWindowDragWithEvent:event];
}
@end

// The embedded surface passes clicks through to the web controls. In the
// detached window the same view handles play/pause clicks itself.
@interface YingshiVideoView : NSView
@end

@implementation YingshiVideoView
- (NSView*)hitTest:(NSPoint)point {
    if (pipWindow && self == yingshiVideoView && self.window == pipWindow && NSPointInRect(point, self.frame)) return self;
    return nil;
}
- (BOOL)acceptsFirstMouse:(NSEvent*)event { return YES; }
- (void)mouseDown:(NSEvent*)event {
    if (self.window == pipWindow) {
        [yingshiWebView evaluateJavaScript:@"window.dispatchEvent(new Event('togglevlcpip'))" completionHandler:nil];
    }
}
@end

// libvlc_media_stats_t in the bundled VLC 3 runtime.
typedef struct {
    int readBytes; float inputBitrate;
    int demuxBytes; float demuxBitrate;
    int corrupted, discontinuities, decodedVideo, decodedAudio;
    int displayedPictures, lostPictures, playedAudio, lostAudio;
    int sentPackets, sentBytes; float sendBitrate;
} VLCStats;

typedef struct VLCTrack {
    int id;
    char *name;
    struct VLCTrack *next;
} VLCTrack;

typedef struct {
    void* handle;
    void* instance;
    void* media;
    void* mp;
    void* (*new_fn)(int, const char* const*);
    void (*release_fn)(void*);
    void* (*media_new_location)(void*, const char*);
    int (*media_stats)(void*, VLCStats*);
    void (*media_add_option)(void*, const char*);
    VLCTrack* (*audio_tracks)(void*);
    void (*free_tracks)(VLCTrack*);
    int (*get_track)(void*);
    int (*set_track)(void*, int);
    int (*get_channel)(void*);
    int (*set_channel)(void*, int);
    void (*media_release)(void*);
    void* (*mp_new_from_media)(void*);
    void (*mp_set_nsobject)(void*, void*);
    int (*mp_play)(void*);
    void (*mp_pause)(void*);
    void (*mp_set_pause)(void*, int);
    void (*mp_stop)(void*);
    void (*mp_release)(void*);
    int64_t (*mp_get_time)(void*);
    int64_t (*mp_get_length)(void*);
    void (*mp_set_time)(void*, int64_t);
    int (*mp_is_playing)(void*);
    int (*mp_set_volume)(void*, int);
    float (*mp_set_rate)(void*, float);
    void* (*mp_event_manager)(void*);
    int (*event_attach)(void*, int, void (*)(const void*, void*), void*);
    void (*set_crop)(void*, const char*);
    void (*video_get_size)(void*, unsigned, unsigned*, unsigned*);
} vlc_api;

static vlc_api vlc;
static pthread_mutex_t vlc_lock = PTHREAD_MUTEX_INITIALIZER;
static atomic_int vlc_flags;
static atomic_int vlc_buffer_percent = 100;

static void silencePlayer(void) {
    // libVLC stop may wait on a network read. Silence the output while Go
    // cancels streams and finishes saving any download checkpoints.
    if (vlc.mp) vlc.mp_set_volume(vlc.mp, 0);
}

static void vlc_event_callback(const void* event, void* opaque) {
    // libvlc_event_t has an int type, an object pointer and a payload union.
    const struct { int type; void *object; float cache; } *ev = event;
    switch (ev->type) {
        case 259: // MediaPlayerBuffering
            if (ev->cache >= 0 && ev->cache <= 100) vlc_buffer_percent = (int)ev->cache;
            break;
        case 260: vlc_buffer_percent = 100; break; // Playing
        case 265: atomic_fetch_or(&vlc_flags, 2); break; // EndReached
        case 266: atomic_fetch_or(&vlc_flags, 1); break; // EncounteredError
    }
}

static int resolve_symbols(void) {
    #define RESOLVE(field, name) vlc.field = dlsym(vlc.handle, name); if (!vlc.field) return 0
    RESOLVE(new_fn, "libvlc_new");
    RESOLVE(release_fn, "libvlc_release");
    RESOLVE(media_new_location, "libvlc_media_new_location");
    RESOLVE(media_stats, "libvlc_media_get_stats");
    RESOLVE(media_add_option, "libvlc_media_add_option");
    RESOLVE(audio_tracks, "libvlc_audio_get_track_description");
    RESOLVE(free_tracks, "libvlc_track_description_list_release");
    RESOLVE(get_track, "libvlc_audio_get_track");
    RESOLVE(set_track, "libvlc_audio_set_track");
    RESOLVE(get_channel, "libvlc_audio_get_channel");
    RESOLVE(set_channel, "libvlc_audio_set_channel");
    RESOLVE(media_release, "libvlc_media_release");
    RESOLVE(mp_new_from_media, "libvlc_media_player_new_from_media");
    RESOLVE(mp_set_nsobject, "libvlc_media_player_set_nsobject");
    RESOLVE(mp_play, "libvlc_media_player_play");
    RESOLVE(mp_pause, "libvlc_media_player_pause");
    RESOLVE(mp_set_pause, "libvlc_media_player_set_pause");
    RESOLVE(mp_stop, "libvlc_media_player_stop");
    RESOLVE(mp_release, "libvlc_media_player_release");
    RESOLVE(mp_get_time, "libvlc_media_player_get_time");
    RESOLVE(mp_get_length, "libvlc_media_player_get_length");
    RESOLVE(mp_set_time, "libvlc_media_player_set_time");
    RESOLVE(mp_is_playing, "libvlc_media_player_is_playing");
    RESOLVE(mp_set_volume, "libvlc_audio_set_volume");
    RESOLVE(mp_set_rate, "libvlc_media_player_set_rate");
    RESOLVE(mp_event_manager, "libvlc_media_player_event_manager");
    RESOLVE(event_attach, "libvlc_event_attach");
    RESOLVE(set_crop, "libvlc_video_set_crop_geometry");
    #undef RESOLVE
    vlc.video_get_size = dlsym(vlc.handle, "libvlc_video_get_size");
    return 1;
}

int YingshiVLCInit(const char* libraryPath, const char* pluginPath) {
    if (vlc.instance) return 1;
    if (!vlc.handle) {
        vlc.handle = dlopen(libraryPath, RTLD_NOW | RTLD_LOCAL);
        if (!vlc.handle) return 0;
        if (!resolve_symbols()) return 0;
    }
    setenv("VLC_PLUGIN_PATH", pluginPath, 1);
    const char* args[] = {"--no-video-title-show", "--quiet", "--network-caching=600"};
    vlc.instance = vlc.new_fn(3, args);
    return vlc.instance ? 1 : 0;
}

static void ensure_video_view(void) {
    if (yingshiVideoView || !yingshiWebView) return;
    yingshiVideoView = [[YingshiVideoView alloc] initWithFrame:NSMakeRect(0, 0, 0, 0)];
    [yingshiVideoView setWantsLayer:YES];
    [yingshiVideoView setHidden:YES];
    [yingshiWebView addSubview:yingshiVideoView];
}

static NSString *pipTime(double seconds) {
    long n = (long)seconds;
    if (n >= 3600) return [NSString stringWithFormat:@"%ld:%02ld:%02ld", n/3600, n/60%60, n%60];
    return [NSString stringWithFormat:@"%ld:%02ld", n/60, n%60];
}

static NSTextField *pipElapsed, *pipTotal;
static int pipSession = -1;
static NSTimeInterval pipPendingUntil;

@interface YingshiPiPSlider : NSSlider
@property(nonatomic) BOOL trackingMouse;
@end

@implementation YingshiPiPSlider
- (BOOL)acceptsFirstMouse:(NSEvent*)event { return YES; }
- (void)preview:(NSEvent*)event {
    CGFloat x = [self convertPoint:event.locationInWindow fromView:nil].x;
    CGFloat inset = self.knobThickness / 2;
    double fraction = (x - inset) / MAX(1, NSWidth(self.bounds) - 2*inset);
    self.doubleValue = self.maxValue * MIN(1, MAX(0, fraction));
    pipElapsed.stringValue = pipTime(self.doubleValue);
}
// Track from anywhere on the rail, even when the first click missed the knob.
- (void)mouseDown:(NSEvent*)event {
    if (!self.enabled) return;
    self.trackingMouse = YES;
    [self preview:event];
}
- (void)mouseDragged:(NSEvent*)event {
    if (self.trackingMouse) [self preview:event];
}
- (void)mouseUp:(NSEvent*)event {
    if (!self.trackingMouse) return;
    self.trackingMouse = NO;
    [self preview:event];
    [self changePosition:self];
}
- (void)changePosition:(id)sender {
    if (!self.enabled || pipSession < 0 || self.trackingMouse) return;
    pipElapsed.stringValue = pipTime(self.doubleValue);
    pipPendingUntil = NSProcessInfo.processInfo.systemUptime + 1.5;
    NSString *script = [NSString stringWithFormat:
        @"window.dispatchEvent(new CustomEvent('seekvlcpip',{detail:{session:%d,position:%.3f}}))",
        pipSession, self.doubleValue];
    [yingshiWebView evaluateJavaScript:script completionHandler:nil];
}
@end

static YingshiPiPSlider *pipSlider;

static void addPiPBar(NSView *host) {
    CGFloat width = NSWidth(host.bounds);
    NSView *bar = [[[NSView alloc] initWithFrame:NSMakeRect(0, 0, width, pipBarHeight)] autorelease];
    bar.autoresizingMask = NSViewWidthSizable;
    bar.wantsLayer = YES;
    bar.layer.backgroundColor = [NSColor colorWithSRGBRed:11/255.0 green:19/255.0 blue:40/255.0 alpha:1].CGColor;
    [host addSubview:bar];
    pipElapsed = [NSTextField labelWithString:@"0:00"];
    pipTotal = [NSTextField labelWithString:@"--:--"];
    for (NSTextField *label in @[pipElapsed, pipTotal]) {
        label.font = [NSFont monospacedDigitSystemFontOfSize:11 weight:NSFontWeightMedium];
        label.textColor = [NSColor colorWithWhite:.9 alpha:1];
        label.alignment = NSTextAlignmentCenter;
        label.frame = NSMakeRect(label == pipElapsed ? 4 : width-62, 10, 58, 16);
        if (label == pipTotal) label.autoresizingMask = NSViewMinXMargin;
        [bar addSubview:label];
    }
    pipSlider = [[YingshiPiPSlider alloc] initWithFrame:NSMakeRect(62, 7, width-124, 22)];
    pipSlider.autoresizingMask = NSViewWidthSizable;
    pipSlider.trackFillColor = [NSColor colorWithSRGBRed:99/255.0 green:239/255.0 blue:214/255.0 alpha:1];
    pipSlider.continuous = NO;
    pipSlider.enabled = NO;
    pipSlider.target = pipSlider;
    pipSlider.action = @selector(changePosition:);
    [pipSlider setAccessibilityLabel:@"播放进度"];
    [bar addSubview:pipSlider];
    [pipSlider release];
}

static NSRect pipVideoRect(void) {
    NSRect rect = pipWindow.contentView.bounds;
    rect.origin.y += pipBarHeight;
    rect.size.height -= pipBarHeight;
    return rect;
}

void YingshiPiPProgress(int session, double position, double duration) {
    dispatch_async(dispatch_get_main_queue(), ^{
        if (session != pipSession || pipSlider.trackingMouse || closing) return;
        if (NSProcessInfo.processInfo.systemUptime < pipPendingUntil &&
            fabs(position - pipSlider.doubleValue) > .5) return;
        pipPendingUntil = 0;
        pipSlider.enabled = duration > 0;
        pipSlider.maxValue = duration > 0 ? duration : 1;
        pipSlider.doubleValue = duration > 0 ? position : 0;
        pipElapsed.stringValue = pipTime(position);
        pipTotal.stringValue = duration > 0 ? pipTime(duration) : @"--:--";
    });
}

// Move the existing decoder view between windows. No second media stream,
// seek or audio player is needed, even for a live stream.
static void setVideoPiP(BOOL active) {
    if (!yingshiVideoView || active == (pipWindow && yingshiVideoView.window == pipWindow)) return;
    if (active && !pipWindow) {
        NSRect area = (yingshiWebView.window.screen ?: NSScreen.mainScreen).visibleFrame;
        CGFloat width = MIN(432, NSWidth(area) * .45);
        NSRect frame = NSMakeRect(NSMaxX(area)-width-20, NSMinY(area)+20, width, width*9/16 + pipBarHeight);
        pipWindow = [[NSPanel alloc] initWithContentRect:frame
            styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskResizable
            backing:NSBackingStoreBuffered defer:NO];
        pipWindow.title = @"画中画 · 单击播放或暂停";
        pipWindow.appearance = [NSAppearance appearanceNamed:NSAppearanceNameDarkAqua];
        pipWindow.backgroundColor = NSColor.blackColor;
        pipWindow.level = NSFloatingWindowLevel;
        pipWindow.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces | NSWindowCollectionBehaviorFullScreenAuxiliary;
        pipWindow.hidesOnDeactivate = NO;
        pipWindow.releasedWhenClosed = NO;
        pipWindow.contentMinSize = NSMakeSize(240, 135 + pipBarHeight);
        addPiPBar(pipWindow.contentView);
        pipWindow.delegate = yingshiDelegate;
        [[pipWindow standardWindowButton:NSWindowZoomButton] setHidden:YES];
        [[pipWindow standardWindowButton:NSWindowCloseButton] setToolTip:@"返回主窗口"];
    }
    NSView *host = active ? pipWindow.contentView : yingshiWebView;
    [host addSubview:yingshiVideoView];
    if (seekOverlay) [host addSubview:seekOverlay positioned:NSWindowAbove relativeTo:yingshiVideoView];
    yingshiVideoView.autoresizingMask = active ? NSViewWidthSizable | NSViewHeightSizable : NSViewNotSizable;
    if (active) {
        yingshiVideoView.frame = pipVideoRect();
        [pipWindow orderFront:nil];
    } else {
        pipSlider.trackingMouse = NO;
        pipSession = -1;
        [pipWindow orderOut:nil];
    }
}

static void play_on_main(const char* address, const char* cache, const char* prefetch, const char* adaptive) {
    if (closing || !vlc.instance) return;
    pthread_mutex_lock(&vlc_lock);
    if (vlc.mp) {
        vlc.mp_stop(vlc.mp);
        vlc.mp_release(vlc.mp);
        vlc.mp = NULL;
    }
    if (vlc.media) {
        vlc.media_release(vlc.media);
        vlc.media = NULL;
    }
    vlc_flags = 0;
    vlc_buffer_percent = 100;
    vlc.media = vlc.media_new_location(vlc.instance, address);
    if (!vlc.media) {
        pthread_mutex_unlock(&vlc_lock);
        return;
    }
    vlc.media_add_option(vlc.media, cache);
    vlc.media_add_option(vlc.media, prefetch);
    vlc.media_add_option(vlc.media, adaptive);
    vlc.mp = vlc.mp_new_from_media(vlc.media);
    if (vlc.mp) {
        ensure_video_view();
        if (yingshiVideoView) vlc.mp_set_nsobject(vlc.mp, (void*)yingshiVideoView);
        vlc.set_crop(vlc.mp, videoCrop);
        if (vlc.mp_event_manager && vlc.event_attach) {
            void* manager = vlc.mp_event_manager(vlc.mp);
            vlc.event_attach(manager, 259, vlc_event_callback, NULL);
            vlc.event_attach(manager, 260, vlc_event_callback, NULL);
            vlc.event_attach(manager, 265, vlc_event_callback, NULL);
            vlc.event_attach(manager, 266, vlc_event_callback, NULL);
        }
        if (vlc.mp_play(vlc.mp) < 0) atomic_fetch_or(&vlc_flags, 1);
    }
    pthread_mutex_unlock(&vlc_lock);
}

void YingshiVLCPlay(const char* url, const char* cache, const char* prefetch, const char* adaptive) {
    NSString* clockBuffer = [NSString stringWithUTF8String:cache];
    NSString* adaptiveBuffer = [NSString stringWithUTF8String:adaptive];
    NSString* readAhead = [NSString stringWithUTF8String:prefetch];
    NSString* address = [NSString stringWithUTF8String:url];
    dispatch_async(dispatch_get_main_queue(), ^{
        play_on_main(address.UTF8String, clockBuffer.UTF8String, readAhead.UTF8String, adaptiveBuffer.UTF8String);
    });
}

void YingshiVLCStop(void) {
    dispatch_async(dispatch_get_main_queue(), ^{
        [yingshiVideoView setHidden:YES];
        [seekOverlay setHidden:YES];
        [seekSpinner stopAnimation:nil];
        setVideoPiP(NO);
        pthread_mutex_lock(&vlc_lock);
        if (vlc.mp) { vlc.mp_stop(vlc.mp); vlc.mp_release(vlc.mp); vlc.mp = NULL; }
        if (vlc.media) { vlc.media_release(vlc.media); vlc.media = NULL; }
        pthread_mutex_unlock(&vlc_lock);
    });
}

void YingshiVLCPause(int paused) {
    dispatch_async(dispatch_get_main_queue(), ^{
        pthread_mutex_lock(&vlc_lock);
        if (vlc.mp) vlc.mp_set_pause(vlc.mp, paused);
        pthread_mutex_unlock(&vlc_lock);
    });
}

void YingshiVLCSeek(long long positionMs) {
    dispatch_async(dispatch_get_main_queue(), ^{
        pthread_mutex_lock(&vlc_lock);
        if (vlc.mp) vlc.mp_set_time(vlc.mp, positionMs);
        pthread_mutex_unlock(&vlc_lock);
    });
}

void YingshiVLCSetVolume(int volume) {
    dispatch_async(dispatch_get_main_queue(), ^{
        pthread_mutex_lock(&vlc_lock);
        if (vlc.mp) vlc.mp_set_volume(vlc.mp, volume);
        pthread_mutex_unlock(&vlc_lock);
    });
}

void YingshiVLCSetRate(float rate) {
    dispatch_async(dispatch_get_main_queue(), ^{
        pthread_mutex_lock(&vlc_lock);
        if (vlc.mp) vlc.mp_set_rate(vlc.mp, rate);
        pthread_mutex_unlock(&vlc_lock);
    });
}

void YingshiVLCGetState(double* position, double* duration, int* paused, int* width, int* height, int* displayed) {
    *displayed = -1;
    *position = 0;
    *duration = 0;
    *paused = 1;
    *width = 0;
    *height = 0;
    pthread_mutex_lock(&vlc_lock);
    void* mp = vlc.mp;
    if (mp) {
        VLCStats stats;
        if (vlc.media && vlc.media_stats(vlc.media, &stats)) *displayed = stats.displayedPictures;
        int64_t current = vlc.mp_get_time(mp);
        int64_t length = vlc.mp_get_length(mp);
        if (current > 0) *position = (double)current / 1000.0;
        if (length > 0) *duration = (double)length / 1000.0;
        *paused = vlc.mp_is_playing(mp) ? 0 : 1;
        if (vlc.video_get_size) {
            unsigned w = 0, h = 0;
            vlc.video_get_size(mp, 0, &w, &h);
            *width = (int)w;
            *height = (int)h;
        }
    }
    pthread_mutex_unlock(&vlc_lock);
}

int YingshiVLCTakeFlags(int *percent) {
    *percent = vlc_buffer_percent;
    return atomic_exchange(&vlc_flags, 0) | (*percent < 100 ? 4 : 0);
}

int YingshiVLCAudio(int action, int value, int *track, int *channel, VLCTrack **list) {
    pthread_mutex_lock(&vlc_lock);
    int result = -1;
    if (vlc.mp) {
        result = action == 1 ? vlc.set_track(vlc.mp, value) :
                 action == 2 ? vlc.set_channel(vlc.mp, value) : 0;
        if (result == 0) {
            *track = vlc.get_track(vlc.mp);
            *channel = vlc.get_channel(vlc.mp);
            *list = vlc.audio_tracks(vlc.mp);
        }
    }
    pthread_mutex_unlock(&vlc_lock);
    return result;
}

void YingshiVLCFreeTracks(VLCTrack *list) {
    if (list) vlc.free_tracks(list);
}

// Keep the decoder surface attached and visible even when the network is
// slow. A separate, click-through view never obscures the whole picture.
static void showSeekOverlay(BOOL show) {
    if (!seekOverlay && show) {
        seekOverlay = [[YingshiVideoView alloc] initWithFrame:NSMakeRect(0, 0, 144, 80)];
        seekOverlay.wantsLayer = YES;
        seekOverlay.layer.cornerRadius = 12;
        seekOverlay.layer.backgroundColor = [NSColor colorWithWhite:0 alpha:.68].CGColor;
        seekSpinner = [[NSProgressIndicator alloc] initWithFrame:NSMakeRect(56, 35, 32, 32)];
        seekSpinner.style = NSProgressIndicatorStyleSpinning;
        seekSpinner.indeterminate = YES;
        [seekOverlay addSubview:seekSpinner];
        NSTextField *label = [NSTextField labelWithString:@"跳转加载中…"];
        label.textColor = NSColor.whiteColor;
        label.alignment = NSTextAlignmentCenter;
        label.frame = NSMakeRect(0, 10, 144, 18);
        [seekOverlay addSubview:label];
        [yingshiVideoView.superview addSubview:seekOverlay positioned:NSWindowAbove relativeTo:yingshiVideoView];
        seekOverlay.hidden = YES;
    }
    if (show) {
        NSRect rect = yingshiVideoView.frame;
        [seekOverlay setFrameOrigin:NSMakePoint(NSMidX(rect)-72, NSMidY(rect)-40)];
        if (seekOverlay.hidden) [seekSpinner startAnimation:nil];
    } else if (seekOverlay && !seekOverlay.hidden) {
        [seekSpinner stopAnimation:nil];
    }
    seekOverlay.hidden = !show;
}

void YingshiVideoBounds(double x, double y, double width, double height, int visible, int loading, int pip, int session, const char *crop) {
    NSString *geometry = [NSString stringWithUTF8String:crop];
    dispatch_async(dispatch_get_main_queue(), ^{
        ensure_video_view();
        if (!yingshiVideoView) return;
        if (visible && strcmp(videoCrop, geometry.UTF8String) != 0) {
            strlcpy(videoCrop, geometry.UTF8String, sizeof(videoCrop));
            if (vlc.mp) vlc.set_crop(vlc.mp, videoCrop);
        }
        setVideoPiP(visible && pip);
        if (visible && pip && pipSession != session) {
            pipSlider.trackingMouse = NO;
            pipSession = session;
            pipPendingUntil = 0;
            pipSlider.enabled = NO;
            pipSlider.doubleValue = 0;
            pipElapsed.stringValue = @"0:00";
            pipTotal.stringValue = @"--:--";
        }
        NSRect bounds = yingshiWebView.bounds;
        // WKWebView is flipped, so page coordinates already start at the top.
        CGFloat top = [yingshiWebView isFlipped] ? y : (bounds.size.height - y - height);
        yingshiVideoView.frame = (visible && pip) ? pipVideoRect() : NSMakeRect(x, top, width, height);
        [yingshiVideoView setHidden:visible ? NO : YES];
        showSeekOverlay(visible && loading);
    });
}

// This app has no MainMenu.xib. AppKit dispatches Command-key equivalents
// through the main menu to the focused responder, including WKWebView fields.
static void installMainMenu(void) {
    NSMenu* bar = [[NSMenu alloc] initWithTitle:@""];
    NSMenu* app = [[NSMenu alloc] initWithTitle:@"好看视频"];
    [bar addItemWithTitle:app.title action:NULL keyEquivalent:@""].submenu = app;
    [app addItemWithTitle:@"隐藏好看视频" action:@selector(hide:) keyEquivalent:@"h"];
    [app addItem:[NSMenuItem separatorItem]];
    [app addItemWithTitle:@"退出好看视频" action:@selector(terminate:) keyEquivalent:@"q"];
    [app release];

    NSMenu* edit = [[NSMenu alloc] initWithTitle:@"编辑"];
    [bar addItemWithTitle:edit.title action:NULL keyEquivalent:@""].submenu = edit;
    [edit addItemWithTitle:@"撤销" action:NSSelectorFromString(@"undo:") keyEquivalent:@"z"];
    NSMenuItem* redo = [edit addItemWithTitle:@"重做" action:NSSelectorFromString(@"redo:") keyEquivalent:@"z"];
    redo.keyEquivalentModifierMask = NSEventModifierFlagCommand | NSEventModifierFlagShift;
    [edit addItem:[NSMenuItem separatorItem]];
    [edit addItemWithTitle:@"剪切" action:@selector(cut:) keyEquivalent:@"x"];
    [edit addItemWithTitle:@"复制" action:@selector(copy:) keyEquivalent:@"c"];
    [edit addItemWithTitle:@"粘贴" action:@selector(paste:) keyEquivalent:@"v"];
    [edit addItemWithTitle:@"全选" action:@selector(selectAll:) keyEquivalent:@"a"];
    [edit release];

    NSApp.mainMenu = bar;
    [bar release];
}

void RunDesktopWindow(const char* url) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        [NSApp setActivationPolicy:NSApplicationActivationPolicyRegular];
        installMainMenu();
        NSRect frame = NSMakeRect(0, 0, 1280, 800);
        NSWindow* window = [[NSWindow alloc] initWithContentRect:frame
            styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable |
                      NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskResizable |
                      NSWindowStyleMaskFullSizeContentView
            backing:NSBackingStoreBuffered defer:NO];
        [window setTitle:@"好看视频"];
        window.appearance = [NSAppearance appearanceNamed:NSAppearanceNameDarkAqua];
        window.titleVisibility = NSWindowTitleHidden;
        window.titlebarAppearsTransparent = YES;
        window.titlebarSeparatorStyle = NSTitlebarSeparatorStyleNone;
        window.backgroundColor = [NSColor colorWithSRGBRed:9/255.0 green:14/255.0 blue:32/255.0 alpha:1];
        [window center];
        WKWebViewConfiguration* configuration = [[WKWebViewConfiguration alloc] init];
        WKUserScript* inset = [[WKUserScript alloc] initWithSource:windowInsetScript(window)
            injectionTime:WKUserScriptInjectionTimeAtDocumentStart forMainFrameOnly:YES];
        [configuration.userContentController addUserScript:inset];
        [inset release];
        configuration.preferences.javaScriptCanOpenWindowsAutomatically = YES;
        // AVFoundation/AVPlayer is WebKit's media engine on macOS. Allow it to
        // start playback and enter picture-in-picture without extra clicks.
        configuration.mediaTypesRequiringUserActionForPlayback = WKAudiovisualMediaTypeNone;
        [configuration.preferences setValue:@YES forKey:@"allowsPictureInPictureMediaPlayback"];
        WKWebView* web = [[WKWebView alloc] initWithFrame:frame configuration:configuration];
        web.underPageBackgroundColor = window.backgroundColor;
        yingshiWebView = web;
        NSURL* target = [NSURL URLWithString:[NSString stringWithUTF8String:url]];
        [web loadRequest:[NSURLRequest requestWithURL:target]];
        NSView* content = window.contentView;
        web.frame = content.bounds;
        web.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
        [content addSubview:web];
        YingshiTitleBar* dragArea = [[YingshiTitleBar alloc] initWithFrame:NSZeroRect];
        dragArea.translatesAutoresizingMaskIntoConstraints = NO;
        [content addSubview:dragArea];
        NSLayoutGuide* layout = window.contentLayoutGuide;
        [NSLayoutConstraint activateConstraints:@[
            [dragArea.topAnchor constraintEqualToAnchor:content.topAnchor],
            [dragArea.bottomAnchor constraintEqualToAnchor:layout.topAnchor],
            [dragArea.leadingAnchor constraintEqualToAnchor:content.leadingAnchor],
            [dragArea.trailingAnchor constraintEqualToAnchor:content.trailingAnchor]
        ]];
        [dragArea release];
        yingshiDelegate = [[YingshiWindowDelegate alloc] init];
        [NSApp setDelegate:yingshiDelegate];
        [window setDelegate:yingshiDelegate];
        [window makeKeyAndOrderFront:nil];
        [NSApp activateIgnoringOtherApps:YES];
        [NSApp run];
    }
}

void QuitDesktopApp(void) {
    dispatch_async(dispatch_get_main_queue(), ^{
        beginClosing();
    });
}

// macOS may classify .ts as TypeScript instead of MPEG transport stream.
// Use the same extension list as the player, independent of Launch Services.
@interface VideoPanelFilter : NSObject <NSOpenSavePanelDelegate>
@property(nonatomic, copy) NSSet<NSString*>* extensions;
@end

@implementation VideoPanelFilter
- (BOOL)panel:(id)sender shouldEnableURL:(NSURL*)url {
    NSNumber* directory = nil;
    [url getResourceValue:&directory forKey:NSURLIsDirectoryKey error:nil];
    return directory.boolValue || [self.extensions containsObject:url.pathExtension.lowercaseString];
}
@end

// Called by the loopback server on a worker thread. Cocoa owns the dialog.
char* PickVideoFile(const char* extensions) {
    __block char* result = NULL;
    dispatch_sync(dispatch_get_main_queue(), ^{
        NSOpenPanel* panel = [NSOpenPanel openPanel];
        panel.title = @"打开本地视频";
        panel.canChooseDirectories = NO;
        panel.allowsMultipleSelection = NO;
        VideoPanelFilter* filter = [[VideoPanelFilter alloc] init];
        filter.extensions = [NSSet setWithArray:[[NSString stringWithUTF8String:extensions] componentsSeparatedByString:@" "]];
        panel.delegate = filter;
        if ([panel runModal] == NSModalResponseOK && panel.URL.isFileURL)
            result = strdup(panel.URL.fileSystemRepresentation);
        panel.delegate = nil;
        filter.extensions = nil;
        [filter release];
    });
    return result;
}
