#!/usr/bin/env perl
# Turn messenger-export JSON (new Go exporter format) into a review TSV:
# one row per post, with per-component approval and the reviewers' comments.
#
#   perl reviewdata.pl [options] -o out.tsv  file1.json [file2.json ...]
#
# Options
#   -o FILE        output TSV (default: stdout)
#   --gap SEC      max seconds between two messages of the same post (default 90)
#   --ok LIST      reactions that mean "approved" (default 👍,❤,♥️)
#   --flat         flatten newlines in text/comments to " ⏎ " (one line per row)
#   --reviewers L  comma list of reviewer names; replaces auto-detection
#
# Reviewers are auto-detected: anyone who gave >= 20 OK reactions / approval replies on
# real content (media or long text) across all files, or >= 10 within one group.
# Only reviewers' reactions/replies count as approval; the detected list is printed to stderr.
#
# Model
#   post       = burst of messages by one poster (text, images, videos, links), each optional
#   component  = one message of that burst; a reviewer 👍 on it marks it OK
#   approval   = OK reaction by a reviewer (not the poster), or a reviewer reply that is just
#                👍 / 🚀 / 👌 / (y) / ok / Like sticker  (marks the replied-to component OK)
#   comment    = any other reply (direct or down a reply chain) into the post
#   revision   = poster replying into the post thread with new media/link → appended, flag "rev"
#
# status   OK        approved, no reviewer comment
#          OK_FIXED  reviewer commented, then approved by reply (fix accepted)
#          CHECK     approved by reaction + reviewer comments: order unknown, look at it
#          FIX       reviewer commented, never approved (rejected / needs changes)
#          PENDING   real-looking post, no reviewer signal
#          CHAT?     no signal and no proper caption: probably chatter/screenshot, not a post
use v5.40;
use utf8;
use JSON;            # uses JSON::XS automatically if installed (much faster)
use Getopt::Long;
use Unicode::Normalize qw(NFD);
binmode STDOUT, ':encoding(UTF-8)';
binmode STDERR, ':encoding(UTF-8)';
@ARGV = map { utf8::decode(my $s = $_); $s } @ARGV;

my %opt = (gap => 90, ok => '👍,❤,♥️');
GetOptions(\%opt, 'o=s', 'gap=i', 'ok=s', 'flat', 'reviewers=s') && @ARGV
    or die "usage: $0 [--gap 90] [--ok '👍,❤,♥️'] [--flat] -o out.tsv file.json...\n";
my %OK = map { $_ => 1 } split /,/, $opt{ok};
my $GAP = $opt{gap} * 1000;
my $MINLEN = 80;                                  # text this long stands alone as a caption
my $APPROVE_RE = qr/^\s*(?:👍+|🚀+|👌+|\(y\)|ok+e?|oke+|okie)\s*$/i;

my %pagename = (
    '1gkdfbchuyencuahanoi'         => 'FB - Chuyện của Hà Nội',
    'antoanthxsmacheckbaiquangcao' => 'Quảng Cáo',
    'chotchanbeatnetwork'          => 'FB - Beat Network',
    'chotchanpolicybranding'       => 'Branding',
    'chotchanshowbeat1g'           => 'FB - SHOWBEAT',
    'chottiktokbeatz'              => 'TT - HÀNH TINH BEATZ',
    'finaltiktokbeatvn2026'        => 'TT - BEATVN',
    'kdtittokbeatvn'               => 'TT - BEATVN',
    'kdbeatnow'                    => 'FP - BEAT NOW',
    'kdfbbeatthegame'              => 'FB - BEAT THE GAME',
    'kdfbbeatvnfinal'              => 'FB - Beatvn',
    'kdfbbeatvnlocal'              => 'Beatvn Local',
    'kdfbcaothu'                   => 'FB - Cao thủ',
    'kdfbnghemoi'                  => 'FB - Nghề Mới',
    'kdhelocal'                    => 'Beatvn Local',
    'kdhongtotheheart'             => 'TT - HÓNG TO THE HEART',
    'kdkienkhongngu'               => 'FB - Kiến Không Ngủ',
    'kdkienkhongngutrending'       => 'FB - Kiến Không Ngủ Trending',
    'kdpagebeatvn'                 => 'FB - Beatvn',
    'kdpagehellovietnamfinal'      => 'FB - Hello Vietnam',
    'kdpagehellovietnam'           => 'FB - Hello Vietnam',
    'kdsaigonnghenn'               => 'FB - Sài Gòn Nghenn',
    'kdtiktokcchn'                 => 'TT - CCHN',
    'kdtiktokhelocal'              => 'TT - Local',
    'kdtiktokshowbeat'             => 'TT - SHOWBEAT',
    'kdttbeatthegame'              => 'TT - BEAT THE GAME',
    'kiemduyettiktokhellovietnam'  => 'TT - HELLO VIETNAM',
    'kiemduyetbeatviralworld'      => 'TT - BEAT VIRAL WORLD',
    'kiemduyethongtotheheart'      => 'TT - HÓNG TO THE HEART',
    'kiemduyetinsidethebox'        => 'FB - Inside The Box',
    'sanphamxkiemduyet'            => 'Quảng Cáo',
);

# "🟢 KD FB Cao Thủ" -> "kdfbcaothu"
sub slug ($s) { $s = NFD($s) =~ s/\p{Mn}//gr =~ tr/đĐ/dD/r; lc($s =~ s/[^A-Za-z0-9]//gr) }
sub page_of ($name) { $pagename{ slug($name) } // ($name =~ s/^[^\p{L}\p{N}]+//r) }

# ---------- load: merge files of the same thread, dedupe messages ----------
my %threads;
my $json = JSON->new->utf8;
for my $f (@ARGV) {
    open my $fh, '<:raw', $f or die "$f: $!";
    my $d = $json->decode(do { local $/; <$fh> });
    my $t = $threads{ $d->{threadId} } //= { name => $d->{threadName}, msgs => {} };
    $t->{msgs}{ $_->{id} } //= $_ for @{ $d->{messages} };
    printf STDERR "loaded %5d msgs  %s\n", scalar @{ $d->{messages} }, $f =~ s{.*/}{}r;
}

# ---------- helpers ----------
my $URL_RE = qr{https?://\S+};
sub hhmm ($m) { substr $m->{time}, 11, 5 }
our %REV;    # reviewers of the thread being processed (by name)
sub ok_actors ($m, $any = 0) {
    my %seen;
    grep { !$seen{$_}++ && ($any || $REV{$_}) }
    map  { $_->{actorName} }
    grep { $OK{ $_->{reaction} } && $_->{actorId} ne $m->{senderId} } @{ $m->{reactions} // [] };
}
sub parts ($m) {    # what this message contributes as post content
    my @att  = @{ $m->{attachments} // [] };
    my $text = $m->{text} // '';
    my %p = (imgs => [], vids => [], links => [], text => '');
    for (@att) {
        next unless $_->{kind} eq 'file';
        push @{ $p{ ($_->{mimeType} // '') =~ m{^video/} ? 'vids' : 'imgs' } }, $_->{filename} // $_->{fbid};
    }
    $p{img} = @{ $p{imgs} };
    $p{vid} = @{ $p{vids} };
    my @urls = $text =~ /($URL_RE)/g;
    my @sh = grep { $_->{kind} eq 'share' && !defined $_->{description} } @att;   # description = "x đã xóa…"
    push @urls, grep { defined } map { $_->{link} } @sh;
    push @urls, map { "[share: " . ($_->{title} // $_->{subtitle} // '?') . "]" } @sh
        if @sh && !grep { m{^https?://} } @urls;
    my %u; $p{links} = [ grep { !$u{$_}++ } @urls ];
    $p{text} = $text =~ s/$URL_RE//gr =~ s/^\s+|\s+$//gr;
    $p{sticker} = (grep { $_->{kind} eq 'sticker' } @att)[0];
    $p{media} = $p{img} || $p{vid} || @{ $p{links} };
    return \%p;
}
sub is_approval ($m, $p) {
    return 1 if $p->{sticker} && ($p->{sticker}{label} // '') =~ /thumbs up|like/i;
    return !$p->{media} && ($m->{text} // '') =~ $APPROVE_RE;
}
sub describe ($m, $p) {
    my @d;
    push @d, $p->{text} if length $p->{text};
    push @d, @{ $p->{links} };
    push @d, "[$p->{img} ảnh]" if $p->{img};
    push @d, "[$p->{vid} video]" if $p->{vid};
    push @d, "[sticker: " . ($p->{sticker}{label} // '?') . "]" if $p->{sticker};
    join ' ', @d;
}

# ---------- reviewers: who approves real content ----------
sub is_content ($m, $p) { $p->{media} || length($p->{text}) >= $MINLEN || $p->{text} =~ /\n/ }
my (%rev_all, %rev_thread, %rev_react);   # rev_react{tid}{name}{emoji} = the reaction part of rev_thread
for my $tid (keys %threads) {
    my $t = $threads{$tid};
    my %byid = %{ $t->{msgs} };
    for my $m (values %byid) {
        my $p = parts($m);
        if (is_content($m, $p)) {
            my %seen;    # same rule as ok_actors(): OK reaction, not the poster, once per actor
            for (grep { $OK{ $_->{reaction} } && $_->{actorId} ne $m->{senderId} } @{ $m->{reactions} // [] }) {
                next if $seen{ $_->{actorName} }++;
                $rev_thread{$tid}{ $_->{actorName} }++;
                $rev_react{$tid}{ $_->{actorName} }{ $_->{reaction} }++;
            }
        }
        my $r = $m->{replyTo} or next;
        my $tm = $byid{ $r->{messageId} } or next;
        $rev_thread{$tid}{ $m->{senderName} }++
            if $tm->{senderId} ne $m->{senderId} && is_approval($m, $p) && is_content($tm, parts($tm));
    }
    $rev_all{$_} += $rev_thread{$tid}{$_} for keys %{ $rev_thread{$tid} // {} };
}
my %forced = map { s/^\s+|\s+$//gr => 1 } split /,/, $opt{reviewers} // '';
sub reviewers_of ($tid) {
    return %forced if %forced;
    my $c = $rev_thread{$tid} // {};
    map { $_ => 1 } grep { $rev_all{$_} >= 20 || $c->{$_} >= 10 } keys %$c;
}

# ---------- build posts ----------
my @posts;
for my $tid (sort keys %threads) {
    my $t    = $threads{$tid};
    my $page = page_of($t->{name});
    local %REV = reviewers_of($tid);
    # one line per reviewer: name, total score, then one fixed column per OK reaction
    # (same emoji in the same column on every line, so the numbers line up)
    my @rv = sort { ($rev_thread{$tid}{$b} // 0) <=> ($rev_thread{$tid}{$a} // 0) } keys %REV;
    printf STDERR "%s  (%s)\n", $page, @rv ? scalar(@rv) . (@rv == 1 ? ' reviewer' : ' reviewers') : 'no reviewers';
    for my $name (@rv) {
        my $e = $rev_react{$tid}{$name} // {};
        printf STDERR "    %-22s %5d %s\n", $name, $rev_thread{$tid}{$name} // 0,
            join '', map { sprintf '   %s %5s', $_, $e->{$_} || '-' } split /,/, $opt{ok};
    }
    my @msgs = sort { $a->{timestamp} <=> $b->{timestamp} } values %{ $t->{msgs} };
    my @p    = map { parts($_) } @msgs;

    # index of the next message by the same sender (lookahead for "caption then image")
    my (%last, @next);
    for my $i (reverse 0 .. $#msgs) {
        $next[$i] = $last{ $msgs[$i]{senderId} };
        $last{ $msgs[$i]{senderId} } = $i;
    }

    my (%post_of, %open);
    for my $i (0 .. $#msgs) {
        my ($m, $p) = ($msgs[$i], $p[$i]);
        next unless $m->{type} eq 'message';
        my $who = $m->{senderName};

        # 1. reply into an existing post thread
        if (my $r = $m->{replyTo}) {
            if (my $post = $post_of{ $r->{messageId} }) {
                $post_of{ $m->{id} } = $post;
                if ($m->{senderId} ne $post->{poster_id} && $REV{$who} && is_approval($m, $p)) {
                    push @{ $post->{approvals} }, { by => $who, ts => $m->{timestamp} };
                    if (my $c = $post->{comp}{ $r->{messageId} }) { $c->{ok}{$who} = 1 }
                } elsif ($m->{senderId} eq $post->{poster_id} && $p->{media}) {
                    add_component($post, $m, $p, 'rev');
                } else {
                    push @{ $post->{comments} }, {
                        by => $who, ts => $m->{timestamp}, reviewer => $REV{$who} && $m->{senderId} ne $post->{poster_id},
                        line => hhmm($m) . " $who: " . describe($m, $p),
                    };
                }
                next;
            }
        }

        # 2. is this message post content?
        my $open = $open{ $m->{senderId} };
        $open = undef if $open && $m->{timestamp} - $open->{last_ts} > $GAP;
        my $strong = $p->{media} || length($p->{text}) >= $MINLEN || $p->{text} =~ /\n/
                     || (ok_actors($m) && length $p->{text});
        my $weak = !$strong && length $p->{text} && !$m->{replyTo} && !$p->{sticker} && !$m->{mentions} && do {
            my $n = $next[$i];      # short caption right before the media of the same post
            ($open && !$open->{has_text})
                || (defined $n && $p[$n]{media} && !length $p[$n]{text}
                    && $msgs[$n]{timestamp} - $m->{timestamp} <= $GAP);
        };
        if (!$strong && !$weak) {   # chatter; keep poster's own notes next to an open post
            if ($open && !$m->{replyTo} && length describe($m, $p)) {
                $post_of{ $m->{id} } = $open;
                push @{ $open->{comments} }, { by => $who, ts => $m->{timestamp}, reviewer => 0,
                                               line => hhmm($m) . " $who: " . describe($m, $p) };
            }
            next;
        }
        next if $m->{replyTo} && !$p->{media};          # reply to unrelated chatter

        # 3. start a new post or extend the open one (a second caption starts a new post)
        my $flag;
        if ($open && length $p->{text} && $open->{has_text}) { $open = undef; $flag = 'split' }
        if (!$open) {
            $open = $open{ $m->{senderId} } = {
                page => $page, thread => $t->{name}, poster => $who, poster_id => $m->{senderId},
                id => $m->{id}, time => $m->{time}, comp => {}, order => [],
                approvals => [], comments => [], flags => {},
            };
            $open->{flags}{$flag} = 1 if $flag;
            push @posts, $open;
        }
        add_component($open, $m, $p);
        $post_of{ $m->{id} } = $open;
    }
}

sub add_component ($post, $m, $p, $flag = undef) {
    my $c = { %$p, id => $m->{id}, ok => { map { $_ => 1 } ok_actors($m) }, likes => [ ok_actors($m, 1) ] };
    $post->{comp}{ $m->{id} } = $c;
    push @{ $post->{order} }, $c;
    $post->{last_ts}  = $m->{timestamp};
    $post->{has_text} ||= length $p->{text};
    $post->{caption}  ||= length($p->{text}) >= $MINLEN || $p->{text} =~ /\n/ || %{ $c->{ok} };
    $post->{flags}{$flag} = 1 if $flag;
    $post->{flags}{fwd}   = 1 if $m->{forwarded};
    # other reactions (😡 👎 😆…) from non-posters are worth seeing
    for (grep { !$OK{ $_->{reaction} } && $_->{actorId} ne $m->{senderId} } @{ $m->{reactions} // [] }) {
        push @{ $post->{comments} }, { by => $_->{actorName}, ts => $m->{timestamp}, reviewer => 0,
                                       line => "[$_->{reaction}] $_->{actorName}" };
    }
}

# ---------- output ----------
sub cell ($v) {
    $v //= '';
    $v =~ tr/\t/ /;
    $v =~ s/\r?\n/ ⏎ /g if $opt{flat};
    $v =~ /["\n\r]/ ? '"' . ($v =~ s/"/""/gr) . '"' : $v;
}

my $out = \*STDOUT;
if ($opt{o}) { open $out, '>:encoding(UTF-8)', $opt{o} or die "$opt{o}: $!" }
# same columns as beatdata.pl (no header row), plus comments and status:
#   date  page  sender  content  photos  videos  link  kdv  approved  comments  status  likes
#   (likes = everyone, reviewer or not, who gave an OK reaction to any component, poster excluded)

my %stat;
for my $post (sort { $a->{page} cmp $b->{page} || $a->{time} cmp $b->{time} } @posts) {   # by group, then time
    my @c = @{ $post->{order} };
    my %by;
    $by{$_}++ for map { keys %{ $_->{ok} } } @c;
    $by{ $_->{by} }++ for @{ $post->{approvals} };

    # status from the last reviewer signal
    # (reactions carry no timestamp, so only reply-approvals can be ordered against comments)
    my $last_ok  = 0; $last_ok = $_ > $last_ok ? $_ : $last_ok for map { $_->{ts} } @{ $post->{approvals} };
    my @rc       = grep { $_->{reviewer} } @{ $post->{comments} };
    my $last_cmt = @rc ? $rc[-1]{ts} : 0;
    my $status   = !%by && !@rc        ? ($post->{caption} ? 'PENDING' : 'CHAT?')
                 : !%by                ? 'FIX'                         # commented, never approved
                 : !@rc                ? 'OK'
                 : $last_ok > $last_cmt ? 'OK_FIXED'                   # approved after feedback
                 :                        'CHECK';                     # approved, then commented
    $stat{$status}++;
    my %seen;
    my @likes = grep { !$seen{$_}++ } map { @{ $_->{likes} } } @c;

    say $out join "\t", map { cell($_) }
        join('/', reverse split /-/, substr($post->{time}, 2, 8)),     # dd/mm/yy
        $post->{page},
        $post->{poster},
        join(' | ', map { tr/\n\r/  /r } grep { length } map { $_->{text} } @c),
        join("\n", map { @{ $_->{imgs} } } @c),
        join("\n", map { @{ $_->{vids} } } @c),
        join("\n", map { @{ $_->{links} } } @c),
        join(', ', sort keys %by),
        ($status =~ /^OK|^CHECK/ ? 1 : ''),
        join("\n", map { $_->{line} } @{ $post->{comments} }),
        $status,
        join(', ', @likes);
}
printf STDERR "%d posts: %s\n", scalar @posts, join ', ', map { "$_=$stat{$_}" } sort keys %stat;
