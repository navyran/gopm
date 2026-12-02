/* index.js */
var W = {};
var vm = new Vue({
    el: "#app",
    data: {
        isConnectionAlive: true,
        log: {
            content: '',
            encoding: 'utf-8',
            follow: true,
            line_count: 0,
        },
        programs: [],
        slaves: [],
        edit: {
            program: null,
        }
    },
    methods: {
        addNewProgram: function (slave) {
            $("#newProgram").modal({
                show: true,
                backdrop: 'static',
            }).data("slave", slave);
        },
        formNewProgram: function () {
            var url = "/api/programs",
                data = $("#formNewProgram").serialize(),
                name = $("#formNewProgram").find("[name=name]").val(),
                disablechars = "./\\";
            if (!name) {
                alert(gopmLocale.t('Enter a program name.'));
                return false
            }
            if (disablechars.indexOf(name[0]) != -1) {
                alert(gopmLocale.t('Program names cannot start with a dot, slash, or backslash.'));
                return false
            }
            var slave = $("#newProgram").data("slave");
            if (slave !== undefined && slave !== "") {
                url = "/distributed/" + slave + url;
            }
            $.ajax({
                type: "POST",
                url: url,
                data: data,
                success: function (data) {
                    if (data.status === 0) {
                        $("#newProgram").modal('hide');
                    } else {
                        window.alert(data.error);
                    }
                },
                error: function (err) {
                    alert(err.responseText)
                }
            });
        },

        showEditProgram: function (p, slave) {
            this.edit.program = Object.assign({}, p); // here require polyfill.min.js
            $("#programEdit").data("slave",slave).modal('show');
        },

        editProgram: function () {
            var p = this.edit.program;
            var requestUrl = "/api/programs/" + p.name
            var slave = $("#programEdit").data("slave");
            if (slave !== undefined && slave !== "") {
                requestUrl = "/distributed/" + slave + requestUrl;
            }
            $.ajax({
                url: requestUrl,
                method: "PUT",
                data: JSON.stringify(p),
            }).then(function (ret) {
                $("#programEdit").modal('hide');
            })
        },
        updateBreadcrumb: function () {
            var pathname = decodeURI(location.pathname || "/");
            var parts = pathname.split('/');
            this.breadcrumb = [];
            if (pathname == "/") {
                return this.breadcrumb;
            }
            var i = 2;
            for (; i <= parts.length; i += 1) {
                var name = parts[i - 1];
                var path = parts.slice(0, i).join('/');
                this.breadcrumb.push({
                    name: name + (i == parts.length ? ' /' : ''),
                    path: path
                })
            }
            return this.breadcrumb;
        },
        refresh: function () {
            // ws.send("Hello")
            $.ajax({
                url: "/api/programs",
                success: function (data) {
                    vm.programs = data;
                    Vue.nextTick(function () {
                        $('[data-toggle="tooltip"]').tooltip()
                    })
                }
            });

            $.ajax({
                url: "/distributed/api/programs",
                success: function (data) {
                    vm.slaves = data;
                    Vue.nextTick(function () {
                        $('[data-toggle="tooltip"]').tooltip()
                    })
                }
            });
        },
        /*reload: function () {
            $.ajax({
                url: "/api/reload",
                method: "POST",
                success: function (data) {
                    if (data.status == 0) {
                        alert("reload success");
                    } else {
                        alert(data.value);
                    }
                }
            });
        },
        test: function () {
            console.log("test");
        },*/
        cmdStart: function (name, slave) {
            console.log(name, slave);
            requestUrl = "/api/programs/" + name + "/start";
            if (slave !== undefined && "" !== slave) {
                requestUrl = "/distributed/" + slave + requestUrl;
            }
            $.ajax({
                url: requestUrl,
                method: 'post',
                success: function (data) {
                    console.log(data);
                }
            });
        },
        cmdStop: function (name, slave) {
            requestUrl = "/api/programs/" + name + "/stop";
            if (slave !== undefined && "" !== slave) {
                requestUrl = "/distributed/" + slave + requestUrl;
            }
            $.ajax({
                url: requestUrl,
                method: 'post',
                success: function (data) {
                    console.log(data);
                }
            })
        },
        cmdTail: function (name, slave) {
            W.logPath = "/ws/logs/" + encodeURIComponent(name);
            if (slave !== undefined && "" !== slave) {
                W.logPath = "/distributed/" + slave + W.logPath;
            }
            this.log.follow = true;
            this.reloadLog();
            $("#modalTailf").modal({show: true, keyboard: true});
        },
        reloadLog: function (event) {
            if (!W.logPath) return;
            if (event) this.log.encoding = event.target.value;
            var that = this;
            var decoder = new TextDecoder(this.log.encoding);
            var encoder = new TextEncoder();
            if (W.wsLog) W.wsLog.close();
            this.log.content = "";
            this.log.line_count = 0;
            var connection = newWebsocket(W.logPath + "?format=binary", {
                onmessage: function (evt) {
                    if (W.wsLog !== connection) return;
                    var bytes = typeof evt.data === "string" ? encoder.encode(evt.data) : evt.data;
                    var text = decoder.decode(bytes, {stream: true}).replace(/\x1b\[[0-9;]*m/g, "");
                    if (!text) return;
                    that.log.content += text;
                    that.log.line_count = $.trim(that.log.content).split(/\r\n|\r|\n/).length;
                    if (that.log.follow) {
                        var pre = $(".realtime-log")[0];
                        setTimeout(function () {
                            pre.scrollTop = pre.scrollHeight - pre.clientHeight;
                        }, 1);
                    }
                }
            });
            connection.binaryType = "arraybuffer";
            W.wsLog = connection;
        },
        cmdDelete: function (name, slave) {
            if (!confirm(gopmLocale.t('Confirm delete "{0}"', name))) {
                return
            }
            requestUrl = "/api/programs/" + name;
            if (slave !== undefined && "" !== slave) {
                requestUrl = "/distributed/" + slave + requestUrl
            }
            $.ajax({
                url: requestUrl,
                method: 'delete',
                success: function (data) {
                    console.log(data);
                }
            })
        },
        canStop: function (status) {
            switch (status) {
                case "running":
                case "retry wait":
                    return true;
            }
        },
    }
})

Vue.filter('fromNow', function (value) {
    return moment(value).fromNow();
})

Vue.filter('formatBytes', function (value) {
    var bytes = parseFloat(value);
    if (bytes < 0) return "-";
    else if (bytes < 1024) return bytes + " B";
    else if (bytes < 1048576) return (bytes / 1024).toFixed(0) + " KB";
    else if (bytes < 1073741824) return (bytes / 1048576).toFixed(1) + " MB";
    else return (bytes / 1073741824).toFixed(1) + " GB";
})

Vue.filter('colorStatus', function (value) {
    var makeColorText = function (text, color) {
        return "<span class='status' style='background-color:" + color + "'>" + text + "</span>";
    };
    const labels = new Map([
        ['stopping', ['Stopping', '#996633']], ['running', ['Running', 'green']], ['fatal', ['Fatal', 'red']],
        ['starting', ['Starting', 'gray']], ['stopped', ['Stopped', 'gray']], ['retry wait', ['Retry wait', 'gray']],
        ['exited', ['Exited', 'gray']],
    ]);
    const [text, color] = labels.get(value) || ['Unknown', 'gray'];
    return makeColorText(gopmLocale.t(text), color);
});

Vue.directive('disable', function (value) {
    this.el.disabled = !!value
});

$(function () {
    vm.refresh();

    function newEventWatcher() {
        W.events = newWebsocket("/ws/events", {
            onopen: function (evt) {
                vm.isConnectionAlive = true;
            },
            onmessage: function (evt) {
                console.log("response:" + evt.data);
                vm.refresh();
            },
            onclose: function (evt) {
                W.events = null;
                vm.isConnectionAlive = false;
                console.log("Reconnect after 3s");
                setTimeout(newEventWatcher, 3000)
            }
        });
    };

    newEventWatcher();

    // cancel follow log if people want to see the original data
    $(".realtime-log").bind('mousewheel', function (evt) {
        if (evt.originalEvent.wheelDelta >= 0) {
            vm.log.follow = false;
        }
    });
    $('#modalTailf').on('hide.bs.modal', function () {
        if (W.wsLog) W.wsLog.close();
        W.wsLog = null;
        W.logPath = null;
    });
});